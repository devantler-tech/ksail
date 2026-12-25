package talosprovisioner

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/url"
	"slices"
	"sort"
	"strings"

	clusterapi "github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	clusterautoscalerinstaller "github.com/devantler-tech/ksail/v7/pkg/svc/installer/clusterautoscaler"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provider/hetzner"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	x509 "github.com/siderolabs/crypto/x509"
	talosconfig "github.com/siderolabs/talos/pkg/machinery/config"
	talosconfigtypes "github.com/siderolabs/talos/pkg/machinery/config/config"
	"github.com/siderolabs/talos/pkg/machinery/config/configloader"
	taloscontainer "github.com/siderolabs/talos/pkg/machinery/config/container"
	taloscluster "github.com/siderolabs/talos/pkg/machinery/config/types/cluster"
	"github.com/siderolabs/talos/pkg/machinery/config/types/k8s"
	talosmeta "github.com/siderolabs/talos/pkg/machinery/config/types/meta"
	talosruntime "github.com/siderolabs/talos/pkg/machinery/config/types/runtime"
	"github.com/siderolabs/talos/pkg/machinery/config/types/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/util/retry"
)

const (
	autoscalerConfigSecretName      = "cluster-autoscaler-config"
	autoscalerConfigSecretNamespace = "kube-system"

	// autoscalerDeploymentSelector matches the cluster-autoscaler Deployment via the
	// standard Helm instance label, derived from the installer's ReleaseName so the
	// selector and the chart that stamps the label cannot drift apart.
	autoscalerDeploymentSelector = "app.kubernetes.io/instance=" + clusterautoscalerinstaller.ReleaseName

	// The autoscaler submits each pool's cloudInit verbatim as server user_data.
	hetznerUserDataLimitBytes = hetzner.UserDataLimitBytes
	longhornDefaultDiskLabel  = clusterapi.LonghornDefaultDiskLabel
)

// LabelAutoscaled is a Kubernetes node label stamped on every
// autoscaler-provisioned worker node and on no static baseline worker, giving
// downstream workloads a discriminator to key node affinity off of (e.g. a soft
// preference for baseline nodes so autoscaler nodes stay empty and scale down).
//
// Talos applies the worker config's machine.nodeLabels to the real Node object
// through its node-labels controller, separately from kubelet registration labels.
// The Hetzner cluster
// autoscaler deliberately does NOT push its per-pool nodeConfigs[].labels to the
// kubelet — those only seed the in-memory scheduling-simulation template — so
// stamping the label in the worker cloud-init is the canonical mechanism (see
// kubernetes/autoscaler#8492, closed as working-as-intended).
const LabelAutoscaled = clusterapi.AutoscaledNodeLabel

// labelValueTrue is the string value stamped for boolean marker node/container
// labels (LabelAutoscaled, LabelTalosOwned) — extracted so the repeated literal
// stays a single source of truth.
const labelValueTrue = "true"

// GenerateAutoscalerWorkerConfig generates a stripped Talos worker config
// suitable for autoscaler-provisioned compute-only nodes. It sets
// machine.install.wipe to true, removes machine.disks (autoscaler nodes have
// no attached Hetzner Volumes), removes the Longhorn storage node label from both
// machine.nodeLabels and kubelet registration arguments while
// preserving machine.kubelet.extraMounts for CSI consumer access, and stamps the
// LabelAutoscaled marker node label so workloads can tell autoscaler nodes apart
// from static baseline workers.
//
// poolLabels and poolTaints are the per-pool Kubernetes node labels and taints
// (both nil for a pool without any). They are baked into machine.nodeLabels and
// machine.nodeTaints so they land on the real Node object — the canonical
// mechanism, since the Hetzner cluster-autoscaler does NOT push its per-pool
// nodeConfigs[].labels/taints to the kubelet (those only seed the scale-from-zero
// template; see kubernetes/autoscaler#8492).
func GenerateAutoscalerWorkerConfig(
	workerConfig talosconfig.Provider,
	poolLabels map[string]string,
	poolTaints []corev1.Taint,
) ([]byte, error) {
	if workerConfig == nil {
		return nil, ErrNilWorkerConfig
	}

	patched, err := shapeAutoscalerWorker(workerConfig, poolLabels, poolTaints)
	if err != nil {
		return nil, err
	}

	cfgBytes, err := patched.Bytes()
	if err != nil {
		return nil, fmt.Errorf("marshal autoscaler worker config: %w", err)
	}

	return cfgBytes, nil
}

// shapeAutoscalerWorker gives a worker config the autoscaler worker shape described on
// GenerateAutoscalerWorkerConfig. A pool's boot config and the rebuild of a running
// autoscaler node both use it, so the two cannot drift apart (#7013).
//
// Under the Talos 1.14 contract the node labels and taints live in the
// KubeNodeConfig document, the kubelet arguments in the KubeletConfig document and
// the install settings in the UnattendedInstallConfig document, and Talos refuses
// the matching v1alpha1 fields next to those documents, so each setting follows
// the config's layout (#8366).
func shapeAutoscalerWorker(
	workerConfig talosconfig.Provider,
	poolLabels map[string]string,
	poolTaints []corev1.Taint,
) (talosconfig.Provider, error) {
	layout := autoscalerWorkerLayout{
		nodeDocument:    hasKubeNodeConfig(workerConfig),
		installDocument: hasDocument[*talosruntime.UnattendedInstallConfigV1Alpha1](workerConfig),
	}

	patched, err := workerConfig.PatchV1Alpha1(func(cfg *v1alpha1.Config) error {
		shapeAutoscalerV1Alpha1(cfg, layout, poolLabels, poolTaints)

		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("patch autoscaler worker config: %w", err)
	}

	return shapeAutoscalerDocuments(patched, poolLabels, poolTaints)
}

// autoscalerWorkerLayout records which Talos 1.14 documents own settings that
// older contracts keep in v1alpha1.
type autoscalerWorkerLayout struct {
	nodeDocument    bool
	installDocument bool
}

// shapeAutoscalerV1Alpha1 shapes the v1alpha1 document, leaving alone every field
// a Talos 1.14 document owns.
//
//nolint:staticcheck // legacy v1alpha1 worker fields of configs that predate the 1.14 documents
func shapeAutoscalerV1Alpha1(
	cfg *v1alpha1.Config,
	layout autoscalerWorkerLayout,
	poolLabels map[string]string,
	poolTaints []corev1.Taint,
) {
	if cfg.MachineConfig == nil {
		cfg.MachineConfig = &v1alpha1.MachineConfig{}
	}

	if !layout.installDocument {
		if cfg.MachineConfig.MachineInstall == nil {
			cfg.MachineConfig.MachineInstall = &v1alpha1.InstallConfig{}
		}

		wipe := true
		cfg.MachineConfig.MachineInstall.InstallWipe = &wipe
	}

	cfg.MachineConfig.MachineDisks = nil

	if cfg.MachineConfig.MachineKubelet != nil {
		stripKubeletStorageLabel(cfg.MachineConfig.MachineKubelet.KubeletExtraArgs)
	}

	if !layout.nodeDocument {
		cfg.MachineConfig.MachineNodeLabels = shapeAutoscalerNodeLabels(
			cfg.MachineConfig.MachineNodeLabels,
			poolLabels,
		)
		cfg.MachineConfig.MachineNodeTaints = applyPoolTaints(
			cfg.MachineConfig.MachineNodeTaints,
			poolTaints,
		)
	}
}

// shapeAutoscalerDocuments shapes the Talos 1.14 documents. Each patch leaves a
// config without that document unchanged.
func shapeAutoscalerDocuments(
	config talosconfig.Provider,
	poolLabels map[string]string,
	poolTaints []corev1.Taint,
) (talosconfig.Provider, error) {
	patched, err := taloscontainer.PatchDocument(
		config,
		func(install *talosruntime.UnattendedInstallConfigV1Alpha1) error {
			wipe := true
			install.ProvisioningSpec.Wipe = &wipe

			return nil
		},
	)
	if err != nil {
		return nil, fmt.Errorf("patch autoscaler worker UnattendedInstallConfig: %w", err)
	}

	patched, err = taloscontainer.PatchDocument(
		patched,
		func(kubelet *k8s.KubeletConfigV1Alpha1) error {
			stripKubeletStorageLabel(kubelet.KubeletArgs)

			return nil
		},
	)
	if err != nil {
		return nil, fmt.Errorf("patch autoscaler worker KubeletConfig: %w", err)
	}

	patched, err = taloscontainer.PatchDocument(
		patched,
		func(node *k8s.KubeNodeConfigV1Alpha1) error {
			node.LabelsConfig = shapeAutoscalerNodeLabels(node.LabelsConfig, poolLabels)
			node.TaintsConfig = applyPoolTaints(node.TaintsConfig, poolTaints)

			return nil
		},
	)
	if err != nil {
		return nil, fmt.Errorf("patch autoscaler worker KubeNodeConfig: %w", err)
	}

	return patched, nil
}

// hasDocument reports whether a config carries a document of type D.
func hasDocument[D talosconfigtypes.Document](provider talosconfig.Provider) bool {
	for _, document := range provider.Documents() {
		if _, ok := document.(D); ok {
			return true
		}
	}

	return false
}

// shapeAutoscalerNodeLabels adds the pool labels and the LabelAutoscaled marker to
// a node-label map and removes the Longhorn storage label. It returns the map,
// allocated when it was nil.
func shapeAutoscalerNodeLabels(labels, poolLabels map[string]string) map[string]string {
	if labels == nil {
		labels = map[string]string{}
	}

	maps.Copy(labels, poolLabels)
	delete(labels, longhornDefaultDiskLabel)
	labels[LabelAutoscaled] = labelValueTrue

	return labels
}

// Kubelet registration labels are independent of the node labels. Static workers
// may set the Longhorn label here so storage can schedule immediately on first boot.
// Remove it from every argument value when shaping compute-only autoscaler workers.
func stripKubeletStorageLabel(args talosmeta.Args) {
	values, ok := args.ToMap()["node-labels"]
	if !ok {
		return
	}

	filtered := make([]string, 0, len(values))
	changed := false

	for _, value := range values {
		labels := strings.Split(value, ",")

		kept := slices.DeleteFunc(labels, func(label string) bool {
			key, _, _ := strings.Cut(label, "=")

			return key == longhornDefaultDiskLabel
		})
		changed = changed || len(kept) != len(labels)

		if len(kept) > 0 {
			filtered = append(filtered, strings.Join(kept, ","))
		}
	}

	if !changed {
		return
	}

	switch len(filtered) {
	case 0:
		delete(args, "node-labels")
	case 1:
		args["node-labels"] = talosmeta.NewArgValue(filtered[0], nil)
	default:
		args["node-labels"] = talosmeta.NewArgValue("", filtered)
	}
}

// applyPoolTaints writes the pool's taints into a node-taint map. Talos encodes
// each taint as a map entry keyed by the taint key, with the value formatted as
// "<value>:<effect>" (or "<value>" when the effect is empty). Talos reconciles
// these onto the real Node via its node-labels controller, so they apply even
// under the kubelet NodeRestriction admission plugin. A pool without taints
// leaves the map as it was, nil included.
func applyPoolTaints(taints map[string]string, poolTaints []corev1.Taint) map[string]string {
	if len(poolTaints) == 0 {
		return taints
	}

	if taints == nil {
		taints = map[string]string{}
	}

	for _, taint := range poolTaints {
		value := taint.Value
		if taint.Effect != "" {
			value += ":" + string(taint.Effect)
		}

		taints[taint.Key] = value
	}

	return taints
}

// AutoscalerPoolConfig is the per-pool data the cluster-autoscaler needs to
// provision and simulate nodes for one node pool. Name must match the pool name
// in the autoscaler's --nodes/autoscalingGroups entry (the key the autoscaler
// looks nodeConfigs up by). WorkerConfigYAML is the pool's Talos worker config
// (already including any pool labels/taints), which becomes the pool's cloud-init.
// Labels and Taints are attributed to the pool's scale-from-zero template node so
// the autoscaler scales the pool only for pods that select/tolerate them.
type AutoscalerPoolConfig struct {
	Name             string
	WorkerConfigYAML []byte
	Labels           map[string]string
	Taints           []corev1.Taint
}

// hcloudClusterConfig is the JSON document the Hetzner cluster-autoscaler reads
// from the HCLOUD_CLUSTER_CONFIG environment variable (base64-encoded). It carries
// the snapshot image per architecture and per-pool node configuration. The field
// json tags use the autoscaler's documented camelCase wire format.
type hcloudClusterConfig struct {
	ImagesForArch hcloudImageList             `json:"imagesForArch"`
	NodeConfigs   map[string]hcloudNodeConfig `json:"nodeConfigs"`
}

// hcloudImageList maps CPU architecture to a Hetzner image (name, ID, or label
// selector). KSail only builds amd64 Talos snapshots (ErrARM64SnapshotNotSupported),
// so only amd64 is populated; an arm64 pool would surface a clear missing-image
// error rather than silently booting an amd64 image.
type hcloudImageList struct {
	Arm64 string `json:"arm64,omitempty"`
	Amd64 string `json:"amd64"`
}

// hcloudNodeConfig is one pool's entry under nodeConfigs. cloudInit is used
// verbatim as the new server's user_data; labels and taints seed the
// scale-from-zero template node (the autoscaler does not push them to the kubelet).
type hcloudNodeConfig struct {
	CloudInit string            `json:"cloudInit"`
	Labels    map[string]string `json:"labels,omitempty"`
	Taints    []corev1.Taint    `json:"taints,omitempty"`
}

// buildClusterConfigSecretValue builds the base64-encoded HCLOUD_CLUSTER_CONFIG
// JSON from the snapshot image and per-pool configs. Each pool's cloud-init is
// compressed and size-checked (see compressWorkerConfigToUserData).
func buildClusterConfigSecretValue(
	snapshotImageID string,
	pools []AutoscalerPoolConfig,
) (string, error) {
	clusterConfig := hcloudClusterConfig{
		ImagesForArch: hcloudImageList{Amd64: snapshotImageID},
		NodeConfigs:   make(map[string]hcloudNodeConfig, len(pools)),
	}

	for _, pool := range pools {
		cloudInit, err := compressWorkerConfigToUserData(pool.WorkerConfigYAML)
		if err != nil {
			return "", fmt.Errorf("encode cloud-init for pool %q: %w", pool.Name, err)
		}

		clusterConfig.NodeConfigs[pool.Name] = hcloudNodeConfig{
			CloudInit: cloudInit,
			Labels:    pool.Labels,
			Taints:    pool.Taints,
		}
	}

	jsonBytes, err := json.Marshal(clusterConfig)
	if err != nil {
		return "", fmt.Errorf("marshal autoscaler cluster config: %w", err)
	}

	return base64.StdEncoding.EncodeToString(jsonBytes), nil
}

// snapshotImageIDFromSecret decodes the amd64 snapshot image ID currently stored
// in a cluster-autoscaler-config Secret's HCLOUD_CLUSTER_CONFIG value. It is used
// to detect a Talos OS bump (a new boot image) across an update: a changed image
// ID means existing autoscaler nodes booted from an older snapshot and can only
// adopt the new one by being replaced. A complete pre-migration legacy Secret is
// also a baseline; an unreadable modern value must never fall back to legacy data.
func snapshotImageIDFromSecret(secret *corev1.Secret) (string, error) {
	raw, modern := secret.Data[clusterautoscalerinstaller.AutoscalerConfigHcloudClusterConfigKey]
	if !modern &&
		len(secret.Data["hcloud_image"]) > 0 && len(secret.Data["hcloud_cloud_init"]) > 0 {
		return string(secret.Data["hcloud_image"]), nil
	}

	if len(raw) == 0 {
		return "", ErrAutoscalerClusterConfigMissing
	}

	jsonBytes, err := base64.StdEncoding.DecodeString(string(raw))
	if err != nil {
		return "", fmt.Errorf("decoding autoscaler cluster config: %w", err)
	}

	var clusterConfig hcloudClusterConfig

	err = json.Unmarshal(jsonBytes, &clusterConfig)
	if err != nil {
		return "", fmt.Errorf("parsing autoscaler cluster config: %w", err)
	}

	if clusterConfig.ImagesForArch.Amd64 == "" {
		return "", ErrAutoscalerAMD64ImageMissing
	}

	return clusterConfig.ImagesForArch.Amd64, nil
}

// currentAutoscalerSnapshotImageID returns the amd64 snapshot image ID currently
// recorded in the cluster-autoscaler-config Secret. Only a missing Secret means
// no prior baseline; read and decode failures must stop the update.
func (p *Provisioner) currentAutoscalerSnapshotImageID(ctx context.Context) (string, error) {
	baseline, err := p.currentAutoscalerSnapshotBaseline(ctx)

	return baseline.imageID, err
}

// savedAutoscalerBaseline is what the cluster-autoscaler-config Secret says before this
// update refreshes it.
type savedAutoscalerBaseline struct {
	imageID string
	// imagePending and recyclePending report unfinished work of an earlier update.
	imagePending, recyclePending bool
	// removedPools reports servers with the old setup whose pool was removed.
	removedPools bool
}

func (b savedAutoscalerBaseline) unfinished() bool {
	return b.imagePending || b.recyclePending
}

func (p *Provisioner) currentAutoscalerSnapshotBaseline(
	ctx context.Context,
) (savedAutoscalerBaseline, error) {
	var baseline savedAutoscalerBaseline

	kubeclient, err := p.newSecretKubeclient("autoscaler snapshot probe")
	if err != nil {
		return baseline, err
	}

	secret, err := kubeclient.CoreV1().
		Secrets(autoscalerConfigSecretNamespace).
		Get(ctx, autoscalerConfigSecretName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return baseline, nil
	}

	if err != nil {
		return baseline, fmt.Errorf("getting autoscaler snapshot Secret: %w", err)
	}

	baseline.imageID, err = snapshotImageIDFromSecret(secret)
	_, baseline.imagePending = secret.Annotations[autoscalerImagePendingAnnotation]
	baseline.recyclePending = hasPendingAutoscalerRecycle(secret)
	baseline.removedPools = secret.Annotations[autoscalerRecycleRemovedPoolsAnnotation] != ""

	return baseline, err
}

// compressWorkerConfigToUserData encodes a Talos worker machine config into the
// value the autoscaler stores verbatim as a Hetzner server's user_data.
//
// The result is base64(gzip(config)). Two constraints shape the encoding:
//
//   - Size: Hetzner caps user_data at 32 KiB, but a full Talos worker config is
//     ~40 KiB of YAML and overflows it (issue #5015). gzip shrinks it to a few KiB.
//   - Encoding: the value is embedded as a JSON string (in HCLOUD_CLUSTER_CONFIG)
//     and JSON-marshaled by hcloud-go as user_data, so it must be valid UTF-8 —
//     the base64 wrapper keeps it ASCII; raw gzip bytes would be corrupted.
//
// The Talos hcloud platform base64-decodes user_data (maybeBase64Decode) and then
// un-gzips it (gzip magic is auto-detected) before parsing — supported by every
// KSail-targeted Talos version (the hcloud base64 decode landed in Talos v1.8, 2024).
//
// Unlike the legacy HCLOUD_CLOUD_INIT (which the autoscaler base64-decoded once),
// HCLOUD_CLUSTER_CONFIG's cloudInit is used as-is, so only a single base64 layer
// is applied here.
func compressWorkerConfigToUserData(workerConfigYAML []byte) (string, error) {
	var compressed bytes.Buffer

	gzipWriter := gzip.NewWriter(&compressed)

	_, err := gzipWriter.Write(workerConfigYAML)
	if err != nil {
		return "", fmt.Errorf("gzip autoscaler worker config: %w", err)
	}

	err = gzipWriter.Close()
	if err != nil {
		return "", fmt.Errorf("finalize gzip autoscaler worker config: %w", err)
	}

	// userData is exactly what Hetzner stores and what its 32 KiB limit governs.
	userData := base64.StdEncoding.EncodeToString(compressed.Bytes())
	if len(userData) > hetznerUserDataLimitBytes {
		return "", fmt.Errorf(
			"%w: compressed user_data is %d bytes (limit %d)",
			ErrAutoscalerUserDataTooLarge,
			len(userData),
			hetznerUserDataLimitBytes,
		)
	}

	return userData, nil
}

// ApplyAutoscalerConfigSecret creates or updates the cluster-autoscaler-config
// Secret in kube-system. The Secret holds HCLOUD_CLUSTER_CONFIG: a base64-encoded
// JSON document carrying the Hetzner snapshot image and per-pool node configuration
// (cloud-init, labels, taints) the Kubernetes Cluster Autoscaler uses when
// provisioning and simulating new worker nodes (see buildClusterConfigSecretValue
// and compressWorkerConfigToUserData for the encoding rationale).
//
// It returns whether the Secret's data was created or changed. The autoscaler
// reads this key as an environment variable (valueFrom.secretKeyRef), which
// Kubernetes does not live-reload, so a true result means callers must restart
// the autoscaler Deployment for the new config to reach freshly provisioned nodes.
//
// The write is additive (MergeSecretData), so any legacy hcloud_image /
// hcloud_cloud_init keys from a pre-migration cluster are left in place — harmless
// once HCLOUD_CLUSTER_CONFIG is set (the autoscaler ignores the legacy vars) and
// keeping them avoids a missing-key crash during the brief restart-before-upgrade
// window on a migrating cluster update.
func ApplyAutoscalerConfigSecret(
	ctx context.Context,
	kubeclient kubernetes.Interface,
	snapshotImageID string,
	pools []AutoscalerPoolConfig,
) (bool, error) {
	return applyAutoscalerConfigSecret(ctx, kubeclient, snapshotImageID, pools, false)
}

// applyAutoscalerConfigSecret additionally marks every existing server for replacement
// when needsNewServers is set and the config changed (markAutoscalerRecycle).
func applyAutoscalerConfigSecret(
	ctx context.Context,
	kubeclient kubernetes.Interface,
	snapshotImageID string,
	pools []AutoscalerPoolConfig,
	needsNewServers bool,
) (bool, error) {
	clusterConfig, err := buildClusterConfigSecretValue(snapshotImageID, pools)
	if err != nil {
		return false, err
	}

	desiredData := map[string][]byte{
		clusterautoscalerinstaller.AutoscalerConfigHcloudClusterConfigKey: []byte(clusterConfig),
	}

	secret := &corev1.Secret{
		Name:      autoscalerConfigSecretName,
		Namespace: autoscalerConfigSecretNamespace,
		Data:      desiredData,
	}

	if needsNewServers {
		markAutoscalerRecycle(secret)
	}

	secretsClient := kubeclient.CoreV1().Secrets(autoscalerConfigSecretNamespace)

	existing, err := secretsClient.Get(ctx, autoscalerConfigSecretName, metav1.GetOptions{})
	if err != nil {
		if !apierrors.IsNotFound(err) {
			return false, fmt.Errorf("get autoscaler config secret: %w", err)
		}

		return createOrUpdateAutoscalerSecretOnConflict(ctx, kubeclient, secret, needsNewServers)
	}

	return updateAutoscalerSecretIfNeeded(ctx, kubeclient, existing, desiredData, needsNewServers)
}

// createOrUpdateAutoscalerSecretOnConflict creates the Secret. If a concurrent
// caller already created it between the outer Get and this Create, it falls
// back to a merge-update to stay idempotent. It returns whether the Secret's data
// was created or changed.
func createOrUpdateAutoscalerSecretOnConflict(
	ctx context.Context,
	client kubernetes.Interface,
	secret *corev1.Secret,
	needsNewServers bool,
) (bool, error) {
	secretsClient := client.CoreV1().Secrets(autoscalerConfigSecretNamespace)

	_, err := secretsClient.Create(ctx, secret, metav1.CreateOptions{})
	if err != nil {
		if !apierrors.IsAlreadyExists(err) {
			return false, fmt.Errorf("create autoscaler config secret: %w", err)
		}

		existing, getErr := secretsClient.Get(ctx, autoscalerConfigSecretName, metav1.GetOptions{})
		if getErr != nil {
			return false, fmt.Errorf("get autoscaler config secret after conflict: %w", getErr)
		}

		return updateAutoscalerSecretIfNeeded(ctx, client, existing, secret.Data, needsNewServers)
	}

	return true, nil
}

// updateAutoscalerSecretIfNeeded merges the desired keys into the existing
// Secret. It skips the update when all desired keys already match to avoid
// unnecessary API calls. RetryOnConflict handles 409 responses from concurrent
// updaters. It returns true only when it actually performed an update — if a
// concurrent writer already applied the desired data, it reports false so the
// caller does not roll the autoscaler for a Secret it did not change.
func updateAutoscalerSecretIfNeeded(
	ctx context.Context,
	client kubernetes.Interface,
	existing *corev1.Secret,
	desiredData map[string][]byte,
	needsNewServers bool,
) (bool, error) {
	if !mergeAutoscalerSecretData(existing, desiredData, needsNewServers) {
		return false, nil
	}

	secretsClient := client.CoreV1().Secrets(autoscalerConfigSecretNamespace)
	updated := false

	retryErr := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		latest, getErr := secretsClient.Get(ctx, autoscalerConfigSecretName, metav1.GetOptions{})
		if getErr != nil {
			return fmt.Errorf("get autoscaler config secret for update: %w", getErr)
		}

		if !mergeAutoscalerSecretData(latest, desiredData, needsNewServers) {
			return nil
		}

		_, updateErr := secretsClient.Update(ctx, latest, metav1.UpdateOptions{})
		if updateErr != nil {
			return fmt.Errorf("update autoscaler config secret: %w", updateErr)
		}

		updated = true

		return nil
	})
	if retryErr != nil {
		return false, fmt.Errorf("failed to update autoscaler config secret: %w", retryErr)
	}

	return updated, nil
}

// AutoscalerWorkerTemplateField is the change field `cluster update` reports when
// the rendered worker bootstrap template (the per-pool Talos worker config packed
// into the cluster-autoscaler-config Secret) differs from, or is missing from,
// what the Secret currently holds. The spec-level diff and the running-node
// machine-config drift both miss this — the patch may already be live on static
// workers (patched out-of-band) or there may be no worker node to compare
// against — yet every node the autoscaler subsequently provisions boots from this
// Secret's template, so a stale template silently mints broken nodes (#5194).
const AutoscalerWorkerTemplateField = "autoscalerWorkerTemplate"

const (
	autoscalerTemplateDriftReason = "Talos worker machine config (patches/labels/taints) differs " +
		"from the cluster-autoscaler-config secret; the worker bootstrap template is regenerated so " +
		"new autoscaler nodes match the current talos/ patches"
	autoscalerTemplateAbsentReason = "cluster-autoscaler-config secret is missing while the node " +
		"autoscaler is enabled; the worker bootstrap template is created so new autoscaler nodes " +
		"boot from the current talos/ patches"
	// autoscalerTemplateAbsentDigest is the OldValue/NewValue placeholder shown in
	// the change summary when no template (Secret/key) is present to fingerprint.
	autoscalerTemplateAbsentDigest = "<absent>"
)

// detectAutoscalerTemplateDrift reports whether the rendered worker bootstrap
// template differs from (or is missing from) the cluster-autoscaler-config
// Secret, returning a single in-place Change (or none) so `cluster update` no
// longer reports "No changes detected" for a worker-only talos/ patch change
// (#5194). The actual Secret regeneration is left to the already-idempotent apply
// path (ensureAutoscalerSecretIfNeeded); this only makes the change visible so
// that path runs. It returns a slice to mirror detectInPlaceMachineConfigDrift,
// so callers can append uniformly.
//
// Environmental failures (absent kube client, unreachable cluster) are non-fatal:
// they warn and report no drift, exactly like machine-config drift detection
// (appendInPlaceMachineConfigDrift), so a detection failure never turns
// DiffConfig into an error and drops the spec-level diff. A deterministic render
// failure — notably ErrAutoscalerUserDataTooLarge (#5015) — is surfaced instead,
// so an oversize worker config fails the update loudly rather than silently
// shipping a broken template to future autoscaler nodes.
func (p *Provisioner) detectAutoscalerTemplateDrift(
	ctx context.Context,
) ([]clusterupdate.Change, error) {
	if !p.autoscalerSecretApplicable() {
		return nil, nil
	}

	configBundle := p.talosConfigs.Bundle()
	if configBundle == nil {
		return nil, nil
	}

	pools, err := p.buildAutoscalerPoolConfigs(configBundle)
	if err != nil {
		return nil, fmt.Errorf("rendering autoscaler worker template for drift detection: %w", err)
	}

	existing, readErr := p.readAutoscalerConfigSecret(ctx)
	if readErr != nil {
		_, _ = fmt.Fprintf(
			p.logWriter,
			"  ⚠ Failed to read cluster-autoscaler-config secret for drift detection: %v\n",
			readErr,
		)

		return nil, nil
	}

	return autoscalerTemplateDrift(existing, pools)
}

// readAutoscalerConfigSecret fetches the cluster-autoscaler-config Secret. It
// returns (secret, nil) when present, (nil, nil) when the Secret does not exist —
// a definite "absent" signal callers treat as drift, not an error — and a non-nil
// error only for environmental failures (no kube client, unreachable API) that
// callers must treat as non-fatal.
func (p *Provisioner) readAutoscalerConfigSecret(
	ctx context.Context,
) (*corev1.Secret, error) {
	kubeclient, err := p.newSecretKubeclient("autoscaler template drift")
	if err != nil {
		return nil, err
	}

	secret, err := kubeclient.CoreV1().
		Secrets(autoscalerConfigSecretNamespace).
		Get(ctx, autoscalerConfigSecretName, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil //nolint:nilnil // absent secret is a "drift" signal, not an error
		}

		return nil, fmt.Errorf("get cluster-autoscaler-config secret: %w", err)
	}

	return secret, nil
}

// autoscalerTemplateDrift compares the desired per-pool worker bootstrap templates
// against what the cluster-autoscaler-config Secret holds and returns a single
// in-place Change (or none) when they differ, the Secret/key is absent, or a pool
// was added/removed.
//
// The comparison is over each pool's normalised worker config fingerprint — not
// the raw Secret bytes (see redactedWorkerConfigFingerprint): the cloud-init embeds
// the full worker config, and three classes of field legitimately differ between
// the un-synced local bundle the diff phase renders and the cluster-synced bundle
// the apply path stores, because syncSecretsFromCluster realigns all of them during
// apply (#4963):
//
//   - the PKI private keys, tokens, and cluster secret (neutralised by RedactSecrets);
//   - the cluster control-plane endpoint (CIDR-derived private IP locally vs the
//     control-plane's public IP on the cluster); and
//   - the cluster identity material — the CA *certificates* and the cluster ID.
//
// The last two are NOT secrets RedactSecrets touches (it only nulls private keys),
// and a worker config carries the CA certs with empty keys (workers hold no CA
// private key), so a fresh-PKI local bundle fingerprinted differently from the
// stored Secret on every run — the phantom in-place diff that never converged.
// normalizeForFingerprint substitutes fixed placeholders for the endpoint and the
// cluster identity so the comparison isolates to the machine-config patches,
// labels, and taints this bug is about, keeping idempotent re-runs at "No changes
// detected".
func autoscalerTemplateDrift(
	existing *corev1.Secret,
	pools []AutoscalerPoolConfig,
) ([]clusterupdate.Change, error) {
	desired, err := desiredWorkerTemplateFingerprints(pools)
	if err != nil {
		return nil, err
	}

	current := existingWorkerTemplateFingerprints(existing)

	if maps.Equal(desired, current) {
		return nil, nil
	}

	reason := autoscalerTemplateDriftReason
	if existing == nil {
		reason = autoscalerTemplateAbsentReason
	}

	return []clusterupdate.Change{{
		Field:    AutoscalerWorkerTemplateField,
		OldValue: autoscalerTemplateDigest(current),
		NewValue: autoscalerTemplateDigest(desired),
		Category: clusterupdate.ChangeCategoryInPlace,
		Reason:   reason,
	}}, nil
}

// desiredWorkerTemplateFingerprints maps each pool name to a secrets-redacted
// fingerprint of the worker config that would be packed into the Secret. It also
// size-checks each pool's compressed cloud-init so an oversize worker config
// surfaces ErrAutoscalerUserDataTooLarge here (#5015) rather than being silently
// dropped from change detection.
func desiredWorkerTemplateFingerprints(
	pools []AutoscalerPoolConfig,
) (map[string]string, error) {
	out := make(map[string]string, len(pools))

	for _, pool := range pools {
		// Compress to enforce the 32 KiB user_data ceiling; the value is discarded
		// (the apply path recomputes it) but the error must surface.
		_, err := compressWorkerConfigToUserData(pool.WorkerConfigYAML)
		if err != nil {
			return nil, err
		}

		fingerprint, err := redactedWorkerConfigFingerprint(pool.WorkerConfigYAML)
		if err != nil {
			return nil, fmt.Errorf(
				"fingerprinting autoscaler worker template for pool %q: %w", pool.Name, err,
			)
		}

		out[pool.Name] = fingerprint
	}

	return out, nil
}

// existingWorkerTemplateFingerprints maps each pool name in the
// cluster-autoscaler-config Secret to a secrets-redacted fingerprint of the worker
// config it carries, decoding each pool's gzip+base64 cloud-init the way the
// autoscaler and Talos do. A nil/absent Secret, missing key, or unreadable value
// yields an empty (or partial) map so the caller reports drift and the apply path
// regenerates the Secret.
func existingWorkerTemplateFingerprints(secret *corev1.Secret) map[string]string {
	out := map[string]string{}

	for name, node := range installedAutoscalerNodeConfigs(secret) {
		workerYAML, decodeErr := decodeAutoscalerCloudInit(node.CloudInit)
		if decodeErr != nil {
			continue
		}

		fingerprint, fpErr := redactedWorkerConfigFingerprint(workerYAML)
		if fpErr != nil {
			continue
		}

		out[name] = fingerprint
	}

	return out
}

func installedAutoscalerNodeConfigs(secret *corev1.Secret) map[string]hcloudNodeConfig {
	if secret == nil {
		return nil
	}

	raw := secret.Data[clusterautoscalerinstaller.AutoscalerConfigHcloudClusterConfigKey]
	if len(raw) == 0 {
		return nil
	}

	jsonBytes, err := base64.StdEncoding.DecodeString(string(raw))
	if err != nil {
		return nil
	}

	var clusterConfig hcloudClusterConfig
	if json.Unmarshal(jsonBytes, &clusterConfig) != nil {
		return nil
	}

	return clusterConfig.NodeConfigs
}

// Helm records pool sizes and locations, while the autoscaler takes pool labels
// and taints from its installed worker template. An unreadable template leaves
// the Helm baseline in place so the existing drift check can repair it.
func (p *Provisioner) introspectAutoscalerPoolMetadata(
	ctx context.Context,
	pools []clusterapi.NodePool,
) {
	if p.hetznerOpts == nil || len(pools) == 0 {
		return
	}

	secret, err := p.readAutoscalerConfigSecret(ctx)
	if err != nil {
		return
	}

	applyAutoscalerPoolMetadata(
		pools, p.hetznerOpts.AutoscalerNodePools, installedAutoscalerNodeConfigs(secret),
	)
}

func applyAutoscalerPoolMetadata(
	pools, configuredPools []clusterapi.NodePool,
	installed map[string]hcloudNodeConfig,
) {
	for i := range pools {
		pool := &pools[i]

		node, found := installed[pool.Name]
		if !found {
			continue
		}

		pool.Labels = maps.Clone(node.Labels)
		// KSail adds this marker even when the user omitted it. Preserve it in
		// the baseline if it is explicitly configured or has an unexpected value.
		markerConfigured := slices.ContainsFunc(
			configuredPools,
			func(configured clusterapi.NodePool) bool {
				_, declared := configured.Labels[LabelAutoscaled]

				return configured.Name == pool.Name && declared
			},
		)
		if pool.Labels[LabelAutoscaled] == labelValueTrue && !markerConfigured {
			delete(pool.Labels, LabelAutoscaled)
		}

		pool.Taints = nil
		for _, taint := range node.Taints {
			pool.Taints = append(pool.Taints, clusterapi.NodePoolTaint{
				Key: taint.Key, Value: taint.Value, Effect: clusterapi.TaintEffect(taint.Effect),
			})
		}
	}
}

// decodeAutoscalerCloudInit reverses compressWorkerConfigToUserData: it
// base64-decodes then gunzips a pool's cloud-init back to the worker config bytes.
func decodeAutoscalerCloudInit(cloudInit string) ([]byte, error) {
	compressed, err := base64.StdEncoding.DecodeString(cloudInit)
	if err != nil {
		return nil, fmt.Errorf("base64-decode cloud-init: %w", err)
	}

	gzipReader, err := gzip.NewReader(bytes.NewReader(compressed))
	if err != nil {
		return nil, fmt.Errorf("open gzip cloud-init: %w", err)
	}

	defer func() { _ = gzipReader.Close() }()

	decompressed, err := io.ReadAll(gzipReader)
	if err != nil {
		return nil, fmt.Errorf("gunzip cloud-init: %w", err)
	}

	return decompressed, nil
}

// fingerprintEndpointPlaceholder is the canonical cluster control-plane endpoint
// substituted into a worker config before fingerprinting. The diff phase renders
// the desired template from the un-synced local bundle (a CIDR-derived private
// endpoint) while the apply path writes the Secret from the cluster-synced bundle
// (the control-plane's public endpoint) — syncSecretsFromCluster realigns the
// endpoint exactly as it realigns the PKI (#4963). The endpoint is not a secret,
// so RedactSecrets leaves it in place; substituting a fixed value keeps an
// endpoint-only difference from reading as drift on every run, isolating the
// comparison to the machine-config patches, labels, and taints (see
// autoscalerTemplateDrift).
const fingerprintEndpointPlaceholder = "https://cluster-endpoint:6443"

// redactedWorkerConfigFingerprint returns a short, stable fingerprint of a worker
// config's secrets-redacted, canonical encoding (the same normalisation
// configFingerprint uses), with the cluster control-plane endpoint and cluster
// identity material (CA certificates and cluster ID) normalised to fixed
// placeholders, so two configs that differ only in PKI, endpoint, or cluster
// identity — all realigned from the running cluster during apply (#4963) —
// fingerprint identically.
func redactedWorkerConfigFingerprint(workerYAML []byte) (string, error) {
	provider, err := configloader.NewFromBytes(workerYAML)
	if err != nil {
		return "", fmt.Errorf("load worker config for fingerprint: %w", err)
	}

	provider, err = normalizeForFingerprint(provider)
	if err != nil {
		return "", err
	}

	return configFingerprint(provider), nil
}

// normalizeForFingerprint substitutes fixed placeholders for the parts of a worker
// config that syncSecretsFromCluster realigns from the running cluster during apply
// (#4963) but RedactSecrets does not neutralise: the cluster control-plane endpoint
// (CIDR-derived private IP locally vs the control-plane's public IP on the cluster)
// and the cluster identity material (the CA certificates and the cluster ID).
// RedactSecrets — applied later by configFingerprint — only nulls private keys,
// tokens, and the cluster secret, never the CA certificates or the cluster ID; and
// a worker config carries the CA certs with empty keys (workers hold no CA private
// key), so without this step a freshly generated local bundle fingerprints
// differently from the cluster-synced Secret on every run, leaking a phantom
// in-place diff that never converges. Structure is otherwise preserved, so configs
// that do and do not define a field still fingerprint differently — but both sides
// of the autoscaler comparison come from the same bundle shape, so they always
// agree on each field's presence.
func normalizeForFingerprint(
	provider talosconfig.Provider,
) (talosconfig.Provider, error) {
	placeholder, err := url.Parse(fingerprintEndpointPlaceholder)
	if err != nil {
		return nil, fmt.Errorf("parse endpoint placeholder for fingerprint: %w", err)
	}

	patched, err := provider.PatchV1Alpha1(func(cfg *v1alpha1.Config) error {
		normalizeEndpoint(cfg, placeholder)
		normalizeClusterIdentity(cfg)

		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("normalize worker config for fingerprint: %w", err)
	}

	return normalizeDocumentsForFingerprint(patched, placeholder)
}

// normalizeDocumentsForFingerprint applies the same placeholders to the Talos
// 1.14 documents that hold the endpoint (KubeClusterConfig), the accepted
// Kubernetes CA certificates (KubeAPIServerCAConfig) and the cluster ID
// (DiscoveryIdentityConfig) instead of v1alpha1. Each patch leaves a config
// without that document unchanged.
func normalizeDocumentsForFingerprint(
	config talosconfig.Provider,
	placeholder *url.URL,
) (talosconfig.Provider, error) {
	patched, err := taloscontainer.PatchDocument(
		config,
		func(cluster *k8s.KubeClusterConfigV1Alpha1) error {
			if cluster.ClusterEndpointConfig.URL != nil {
				cluster.ClusterEndpointConfig = talosmeta.URL{URL: placeholder}
			}

			return nil
		},
	)
	if err != nil {
		return nil, fmt.Errorf("normalize KubeClusterConfig for fingerprint: %w", err)
	}

	patched, err = taloscontainer.PatchDocument(
		patched,
		func(ca *k8s.KubeAPIServerCAConfigV1Alpha1) error {
			for index := range ca.APIAcceptedCAs {
				ca.APIAcceptedCAs[index] = redactedSecretPlaceholder
			}

			return nil
		},
	)
	if err != nil {
		return nil, fmt.Errorf("normalize KubeAPIServerCAConfig for fingerprint: %w", err)
	}

	patched, err = taloscontainer.PatchDocument(
		patched,
		func(identity *taloscluster.DiscoveryIdentityConfigV1Alpha1) error {
			if identity.MetaClusterID != "" {
				identity.MetaClusterID = redactedSecretPlaceholder
			}

			return nil
		},
	)
	if err != nil {
		return nil, fmt.Errorf("normalize DiscoveryIdentityConfig for fingerprint: %w", err)
	}

	return patched, nil
}

// normalizeEndpoint substitutes the cluster control-plane endpoint with a fixed
// placeholder. It is a no-op when the config carries no endpoint.
//
//nolint:staticcheck // legacy v1alpha1 worker fields; the 1.14 document move is separate
func normalizeEndpoint(cfg *v1alpha1.Config, placeholder *url.URL) {
	if cfg.ClusterConfig == nil ||
		cfg.ClusterConfig.ControlPlane == nil ||
		cfg.ClusterConfig.ControlPlane.Endpoint == nil {
		return
	}

	cfg.ClusterConfig.ControlPlane.Endpoint = &v1alpha1.Endpoint{URL: placeholder}
}

// normalizeClusterIdentity substitutes the cluster identity material — the cluster
// ID and the machine/cluster CA certificates — with fixed placeholders, since
// syncSecretsFromCluster realigns all of it from the running cluster during apply
// (#4963). RedactSecrets nulls the CA private keys but never the certificates, and
// a worker config carries no CA private key, so the certificates must be
// neutralised here for a fresh-PKI local bundle to fingerprint identically to the
// synced Secret. Only the CA fields a worker config actually carries (machine CA,
// cluster CA, cluster ID) are handled; the aggregator/etcd/service-account material
// is control-plane-only and never present in the worker configs fingerprinted here.
//
//nolint:staticcheck // legacy v1alpha1 worker fields; the 1.14 document move is separate
func normalizeClusterIdentity(cfg *v1alpha1.Config) {
	if cfg.MachineConfig != nil {
		neutralizeCertificate(cfg.MachineConfig.MachineCA)
	}

	if cfg.ClusterConfig == nil {
		return
	}

	if cfg.ClusterConfig.ClusterID != "" {
		cfg.ClusterConfig.ClusterID = redactedSecretPlaceholder
	}

	neutralizeCertificate(cfg.ClusterConfig.ClusterCA)
}

// neutralizeCertificate replaces a CA's certificate and key bytes with a fixed
// placeholder so two configs differing only in PKI fingerprint identically. It
// mirrors RedactSecrets' redactBytes semantics — a no-op on an absent struct or an
// empty field — so an empty CA key (the common worker-config case) stays empty on
// both sides of the comparison.
func neutralizeCertificate(cert *x509.PEMEncodedCertificateAndKey) {
	if cert == nil {
		return
	}

	if len(cert.Crt) > 0 {
		cert.Crt = []byte(redactedSecretPlaceholder)
	}

	if len(cert.Key) > 0 {
		cert.Key = []byte(redactedSecretPlaceholder)
	}
}

// autoscalerTemplateDigest renders a poolName→fingerprint map into a single short,
// stable digest for the change summary. An empty map (no template present) renders
// as the absent placeholder.
func autoscalerTemplateDigest(fingerprints map[string]string) string {
	if len(fingerprints) == 0 {
		return autoscalerTemplateAbsentDigest
	}

	names := make([]string, 0, len(fingerprints))
	for name := range fingerprints {
		names = append(names, name)
	}

	sort.Strings(names)

	var builder strings.Builder
	for _, name := range names {
		builder.WriteString(name)
		builder.WriteByte('=')
		builder.WriteString(fingerprints[name])
		builder.WriteByte(';')
	}

	sum := sha256.Sum256([]byte(builder.String()))

	return hex.EncodeToString(sum[:])[:fingerprintLength]
}
