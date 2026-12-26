package vclusterprovisioner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	vclusterconfigmanager "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/vcluster"
	"github.com/devantler-tech/ksail/v7/pkg/k8s"
	kubernetesprovider "github.com/devantler-tech/ksail/v7/pkg/svc/provider/kubernetes"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clustererr"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/internal/nested"
	loftlog "github.com/loft-sh/log"
	"github.com/loft-sh/vcluster/pkg/cli"
	cliconfig "github.com/loft-sh/vcluster/pkg/cli/config"
	"github.com/loft-sh/vcluster/pkg/cli/find"
	"github.com/loft-sh/vcluster/pkg/cli/flags"
	"github.com/sirupsen/logrus"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

const (
	// vclusterAPIServerPort is the API server port exposed by the vCluster pod.
	vclusterAPIServerPort = 8443
	// vclusterWaitTimeout is the default maximum time to wait for vCluster readiness.
	// Overridable via the KSAIL_NESTED_READY_TIMEOUT environment variable (see
	// nested.ReadyTimeoutEnvVar / vclusterReadyTimeout) so CI can grant a slow-but-healthy
	// nested cluster more headroom under runner contention without changing the default.
	vclusterWaitTimeout = 10 * time.Minute
	// vclusterWaitInterval is the polling interval when waiting for the cluster.
	vclusterWaitInterval = 5 * time.Second
	// installCheckTimeout limits the look at the host cluster after a failed install.
	installCheckTimeout = 30 * time.Second
)

// KubernetesProvisioner provisions vCluster instances on a host Kubernetes cluster
// using the vCluster SDK's Helm driver. Unlike the Docker-based Provisioner (Vind),
// this deploys vCluster as a standard Helm release into a namespace on the host cluster.
//
// Kubeconfig is extracted manually from the vc-<name> Secret and a port-forward is
// established to the vCluster pod, bypassing ConnectHelm which blocks indefinitely.
type KubernetesProvisioner struct {
	clusterName      string
	hostContext      string
	kubeconfigPath   string
	hostClientset    kubernetes.Interface
	restConfig       *rest.Config
	k8sProvider      *kubernetesprovider.Provider
	dynamicClient    dynamic.Interface
	gatewayClassName string
	valuesPath       string
	disableFlannel   bool
	installChart     chartInstaller
}

// chartInstaller deploys the vCluster chart. It is cli.CreateHelm outside of tests.
type chartInstaller func(
	ctx context.Context, options *cli.CreateOptions, globalFlags *flags.GlobalFlags,
	vClusterName string, log loftlog.Logger,
) error

// KubernetesProvisionerConfig holds configuration for creating a KubernetesProvisioner.
type KubernetesProvisionerConfig struct {
	// ClusterName is the nested vCluster name.
	ClusterName string
	// HostContext is the kubeconfig context for the host Kubernetes cluster.
	HostContext string
	// KubeconfigPath is the path to the kubeconfig file.
	KubeconfigPath string
	// HostClientset is the Kubernetes client for the host cluster.
	HostClientset kubernetes.Interface
	// RestConfig is the REST config for the host cluster (needed for port-forwarding).
	RestConfig *rest.Config
	// K8sProvider is the Kubernetes infrastructure provider (needed for port-forwarding).
	K8sProvider *kubernetesprovider.Provider
	// DynamicClient is the dynamic client for Gateway API resources.
	DynamicClient dynamic.Interface
	// GatewayClassName is the Gateway class for API exposure (empty = no gateway).
	GatewayClassName string
	// ValuesPath is the optional path to a vcluster.yaml values file.
	ValuesPath string
	// DisableFlannel disables the built-in flannel CNI in the vCluster.
	DisableFlannel bool
}

// NewKubernetesProvisioner creates a KubernetesProvisioner for vCluster-on-Kubernetes.
func NewKubernetesProvisioner(cfg KubernetesProvisionerConfig) (*KubernetesProvisioner, error) {
	kubeconfigPath, err := k8s.ResolveKubeconfigPath(cfg.KubeconfigPath)
	if err != nil {
		return nil, fmt.Errorf("resolve kubeconfig path: %w", err)
	}

	return &KubernetesProvisioner{
		clusterName:      cfg.ClusterName,
		hostContext:      cfg.HostContext,
		kubeconfigPath:   kubeconfigPath,
		hostClientset:    cfg.HostClientset,
		restConfig:       cfg.RestConfig,
		k8sProvider:      cfg.K8sProvider,
		dynamicClient:    cfg.DynamicClient,
		gatewayClassName: cfg.GatewayClassName,
		valuesPath:       cfg.ValuesPath,
		disableFlannel:   cfg.DisableFlannel,
		installChart:     cli.CreateHelm,
	}, nil
}

// Create provisions a vCluster on the host Kubernetes cluster using the Helm driver.
// After chart installation, it manually extracts the kubeconfig from the vc-<name>
// Secret and sets up a port-forward to the vCluster pod (bypassing ConnectHelm which
// blocks indefinitely on port-forwarding).
func (p *KubernetesProvisioner) Create(
	ctx context.Context,
	name string,
) error {
	// sequential setup steps
	clusterName := p.clusterName
	if clusterName == "" {
		clusterName = name
	}

	namespace := NamespacePrefix + clusterName

	err := p.k8sProvider.WithNestedAPILifecycle(ctx, namespace, func(ctx context.Context) error {
		return p.createNestedCluster(ctx, clusterName, namespace)
	})
	if err != nil {
		return fmt.Errorf("create vCluster: %w", err)
	}

	return nil
}

// Delete removes the vCluster from the host cluster using the Helm driver.
func (p *KubernetesProvisioner) Delete(ctx context.Context, name string) error {
	if p.restConfig == nil || p.restConfig.Host == "" {
		return fmt.Errorf("resolve vCluster deletion host: %w", clustererr.ErrConfigNil)
	}

	clusterName := p.clusterName
	if clusterName == "" {
		clusterName = name
	}

	namespace := NamespacePrefix + clusterName

	err := p.k8sProvider.WithNestedAPILifecycle(ctx, namespace, func(ctx context.Context) error {
		return p.deleteNestedHelmRelease(ctx, clusterName, namespace)
	})
	if err != nil {
		return fmt.Errorf("delete vCluster: %w", err)
	}

	contextName := KubernetesContextName(clusterName)
	_ = k8s.CleanupKubeconfig(p.kubeconfigPath, contextName, contextName, contextName, os.Stdout)
	_, _ = fmt.Fprintf(os.Stdout, "✓ vCluster %q deleted\n", clusterName)

	return nil
}

// Exists checks whether the vCluster runs on the host cluster. A host cluster that does not answer is
// an error: taken for "does not exist", it would let a caller treat the vCluster of someone else as
// its own.
func (p *KubernetesProvisioner) Exists(ctx context.Context, name string) (bool, error) {
	clusterName := p.clusterName
	if clusterName == "" {
		clusterName = name
	}

	namespace := NamespacePrefix + clusterName

	nsExists, err := nested.NamespaceExists(ctx, p.hostClientset, namespace)
	if err != nil {
		return false, fmt.Errorf("check namespace: %w", err)
	}

	if !nsExists {
		return false, nil
	}

	// The chart runs the control plane as a StatefulSet or a Deployment. These are read here because
	// the vCluster library only logs a failed read.
	release := metav1.ListOptions{LabelSelector: "app=vcluster,release=" + clusterName}

	statefulSets, err := p.hostClientset.AppsV1().StatefulSets(namespace).List(ctx, release)
	if err != nil {
		return false, fmt.Errorf("list vCluster stateful sets: %w", err)
	}

	if len(statefulSets.Items) > 0 {
		return true, nil
	}

	deployments, err := p.hostClientset.AppsV1().Deployments(namespace).List(ctx, release)
	if err != nil {
		return false, fmt.Errorf("list vCluster deployments: %w", err)
	}

	return len(deployments.Items) > 0, nil
}

// Kubeconfig returns a kubeconfig for the named vCluster reachable from inside the host cluster
// (where the operator runs), with the API server rewritten to the in-cluster Service address
// (https://<name>.vcluster-<name>.svc:443) and the TLS server name set to the cert's SAN. It
// satisfies the clusterprovisioner.Connector capability and returns clustererr.ErrKubeconfigNotReady
// while the vc-<name> Secret has not been published yet.
func (p *KubernetesProvisioner) Kubeconfig(ctx context.Context, name string) ([]byte, error) {
	clusterName := p.clusterName
	if clusterName == "" {
		clusterName = name
	}

	if clusterName == "" {
		return nil, fmt.Errorf("%w: vcluster name not set", clustererr.ErrConfigNil)
	}

	conn := ConnectionFor(clusterName)

	raw, err := nested.FetchKubeconfigSecret(
		ctx, p.hostClientset, conn.Namespace, conn.SecretName, KubeconfigSecretKey,
	)
	if err != nil {
		return nil, fmt.Errorf("vcluster: %w", err)
	}

	config, err := clientcmd.Load(raw)
	if err != nil {
		return nil, fmt.Errorf("parse vcluster kubeconfig: %w", err)
	}

	for _, cluster := range config.Clusters {
		cluster.Server = conn.Endpoint
		cluster.TLSServerName = InClusterServerName
	}

	out, err := clientcmd.Write(*config)
	if err != nil {
		return nil, fmt.Errorf("serialize vcluster kubeconfig: %w", err)
	}

	return out, nil
}

// Start is not supported for Helm-based vClusters (they run as pods).
func (p *KubernetesProvisioner) Start(_ context.Context, _ string) error {
	return fmt.Errorf(
		"start not supported for vCluster on Kubernetes (pods are always running): %w",
		clustererr.ErrOperationNotSupported,
	)
}

// Stop is not supported for Helm-based vClusters (they run as pods).
func (p *KubernetesProvisioner) Stop(_ context.Context, _ string) error {
	return fmt.Errorf("stop not supported for vCluster on Kubernetes (pods are always running): %w",
		clustererr.ErrOperationNotSupported)
}

// List returns all vCluster instances discovered by the SDK.
func (p *KubernetesProvisioner) List(ctx context.Context) ([]string, error) {
	logger := p.newLogger()

	vclusters, err := find.ListVClusters(ctx, p.hostContext, "", "", logger)
	if err != nil {
		return nil, fmt.Errorf("list vClusters: %w", err)
	}

	var names []string
	for _, vc := range vclusters {
		names = append(names, vc.Name)
	}

	return names, nil
}

// deleteLeftoverNamespace deletes the namespace of a vCluster without a control plane. Create puts the
// labels only on a namespace it creates, so a namespace of someone else stays.
func (p *KubernetesProvisioner) deleteLeftoverNamespace(
	ctx context.Context,
	clusterName, namespace string,
) error {
	namespaces := p.hostClientset.CoreV1().Namespaces()

	found, err := namespaces.Get(ctx, namespace, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}

	if err != nil {
		return fmt.Errorf("get vCluster namespace %s: %w", namespace, err)
	}

	for label, value := range kubernetesprovider.CommonLabels(clusterName) {
		if found.Labels[label] != value {
			return nil
		}
	}

	err = namespaces.Delete(ctx, namespace, metav1.DeleteOptions{
		Preconditions: &metav1.Preconditions{UID: &found.UID},
	})
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete vCluster namespace %s: %w", namespace, err)
	}

	return nil
}

// dumpNestedVClusterFailureDiagnostics is an opt-in (KSAIL_NESTED_DEBUG) diagnostic that dumps
// the vCluster namespace's pod states, events, and logs when the kubeconfig Secret never
// appears. It reveals why the vCluster control-plane pod fails to become Ready on a given host
// (image pull, scheduling, or crash). No-op unless the env var is set.
func (p *KubernetesProvisioner) dumpNestedVClusterFailureDiagnostics(
	ctx context.Context,
	namespace string,
) {
	nested.DumpFailureDiagnostics(ctx, p.hostClientset, namespace)
}

// vclusterReadyTimeout returns the readiness wait budget for nested vCluster
// instances, honoring the KSAIL_NESTED_READY_TIMEOUT override and falling back
// to vclusterWaitTimeout.
func vclusterReadyTimeout() time.Duration {
	return nested.ReadyTimeout(vclusterWaitTimeout)
}

// waitForKubeconfigSecret polls for the vc-<name> Secret until it contains
// the kubeconfig data, matching the approach used by the vCluster SDK itself.
func (p *KubernetesProvisioner) waitForKubeconfigSecret(
	ctx context.Context, clusterName, namespace string,
) ([]byte, error) {
	secretName := SecretPrefix + clusterName

	//nolint:wrapcheck // helper already wraps with "wait for kubeconfig secret" context
	return nested.WaitForKubeconfigSecret(
		ctx, p.hostClientset, namespace, secretName, KubeconfigSecretKey,
		vclusterWaitInterval, vclusterReadyTimeout(),
	)
}

// rewriteVClusterKubeconfig parses the vCluster-generated kubeconfig, rewrites the
// server URL to use the stable exposure address, and renames all entries for uniqueness.
func rewriteVClusterKubeconfig(
	kubeconfigBytes []byte,
	serverURL string,
	clusterName string,
) ([]byte, error) {
	config, err := clientcmd.Load(kubeconfigBytes)
	if err != nil {
		return nil, fmt.Errorf("parse vCluster kubeconfig: %w", err)
	}

	contextName := KubernetesContextName(clusterName)

	// Build a new config with renamed entries
	newConfig := clientcmdapi.NewConfig()
	newConfig.CurrentContext = contextName

	// Copy and rename cluster entries
	for _, cluster := range config.Clusters {
		newCluster := cluster.DeepCopy()
		newCluster.Server = serverURL
		newConfig.Clusters[contextName] = newCluster
	}

	// Copy and rename auth info (user) entries
	for _, authInfo := range config.AuthInfos {
		newConfig.AuthInfos[contextName] = authInfo.DeepCopy()
	}

	// Create the new context
	newConfig.Contexts[contextName] = &clientcmdapi.Context{
		Cluster:  contextName,
		AuthInfo: contextName,
	}

	out, err := clientcmd.Write(*newConfig)
	if err != nil {
		return nil, fmt.Errorf("serialize rewritten kubeconfig: %w", err)
	}

	return out, nil
}

// newHostGlobalFlags creates global flags configured for the host cluster.
func (p *KubernetesProvisioner) newHostGlobalFlags(namespace string) *flags.GlobalFlags {
	configPath, err := cliconfig.DefaultFilePath()
	if err != nil {
		configPath = ""
	}

	return &flags.GlobalFlags{
		Config:    configPath,
		Context:   p.hostContext,
		Namespace: namespace,
	}
}

// newLogger creates a loft-sh/log Logger that writes to stdout.
func (p *KubernetesProvisioner) newLogger() loftlog.Logger {
	return loftlog.NewStreamLogger(os.Stdout, os.Stderr, logrus.InfoLevel)
}

// KubernetesContextName is the kubeconfig context a vCluster created on the Kubernetes provider
// is written under. It differs from the Docker driver's "vcluster-docker_<name>", so callers that
// resolve the created context must use this rather than the distribution default.
func KubernetesContextName(clusterName string) string {
	return "vcluster-" + clusterName
}

// cleanupFailedInstall closes the API port that a failed create opened. The port stays open when the
// chart created the control plane before the error, or when the host cluster does not say: the
// cluster can then still become healthy, and nothing opens its port again. Deletion closes it.
func (p *KubernetesProvisioner) cleanupFailedInstall(
	ctx context.Context,
	exposure *kubernetesprovider.ExposureResult,
	clusterName string,
	installErr error,
) error {
	if !exposure.OpenedPort() {
		return installErr
	}

	checkCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), installCheckTimeout)
	defer cancel()

	installed, err := p.Exists(checkCtx, clusterName)
	if err != nil {
		return errors.Join(installErr, err)
	}

	if installed {
		return installErr
	}

	return fmt.Errorf("install chart: %w", exposure.CleanupOnFailure(ctx, installErr))
}

//nolint:funlen,cyclop // sequential setup with many error-checks and branches
func (p *KubernetesProvisioner) createNestedCluster(
	ctx context.Context, clusterName, namespace string,
) error {
	// Preserve the host kubeconfig's current-context (which MergeKubeconfig would otherwise
	// overwrite with the nested cluster) when the host is resolved from current-context. With an
	// explicit host context configured, leave the user pointed at the new nested cluster.
	restoreContext, err := k8s.PreserveCurrentContextUnlessExplicit(p.kubeconfigPath, p.hostContext)
	if err != nil {
		return fmt.Errorf("preserve host kubeconfig context: %w", err)
	}

	defer restoreContext()

	// Step 1: Pre-create the namespace with KSail labels so it is discoverable
	// via `ksail cluster list --provider Kubernetes`. Setting CreateNamespace: false
	// below prevents the Helm driver from creating it without our labels.
	nsObj := &corev1.Namespace{
		Name:   namespace,
		Labels: kubernetesprovider.CommonLabels(clusterName),
	}

	_, nsErr := p.hostClientset.CoreV1().Namespaces().Create(
		ctx, nsObj, metav1.CreateOptions{},
	)
	if nsErr != nil && !apierrors.IsAlreadyExists(nsErr) {
		return fmt.Errorf("pre-create vCluster namespace %s: %w", namespace, nsErr)
	}

	// Step 1b: Resolve a stable, server-side exposure (Gateway → NodePort) for the vCluster API
	// server. The LoadBalancer tier is skipped to avoid the host LB controller (e.g. K3s
	// klipper-lb) binding the API server port on the node. The Service targets the vCluster pods,
	// which the Helm release creates; the address is resolved up-front for the proxy cert SANs.
	exposure, err := p.k8sProvider.ResolveExposure(
		ctx, p.dynamicClient,
		kubernetesprovider.APIExposureSpec{
			ClusterName:      clusterName,
			Namespace:        namespace,
			BackendSelector:  map[string]string{"app": vclusterChartName, "release": clusterName},
			APIPort:          vclusterAPIServerPort,
			GatewayClassName: p.gatewayClassName,
			HostAddress:      p.restConfig.Host,
			SkipLoadBalancer: true,
		},
	)
	if err != nil {
		return fmt.Errorf("expose vCluster API server: %w", exposure.CleanupOnFailure(ctx, err))
	}

	// Step 2: Deploy the vCluster Helm chart
	opts := &cli.CreateOptions{
		ChartVersion:    vclusterconfigmanager.ChartVersion(),
		ChartName:       vclusterChartName,
		ChartRepo:       "https://charts.loft.sh",
		Connect:         false,
		CreateNamespace: false,
	}

	// Resolve the storage precedence (explicit vcluster.yaml > host StorageClass auto-detect >
	// emptyDir default) before deploying. This fails fast if the user requested persistent
	// storage the host cannot provide, and otherwise decides whether to force emptyDir.
	disablePersistence, err := resolvePersistenceDisabled(ctx, p.hostClientset, p.valuesPath)
	if err != nil {
		return fmt.Errorf("resolve vCluster persistence: %w", exposure.CleanupOnFailure(ctx, err))
	}

	valuesFiles, cleanup, err := buildValuesFiles(
		p.valuesPath, p.disableFlannel, exposure.Address, disablePersistence,
	)
	if err != nil {
		return fmt.Errorf("prepare values files: %w", exposure.CleanupOnFailure(ctx, err))
	}
	defer cleanup()

	opts.Values = valuesFiles

	globalFlags := p.newHostGlobalFlags(namespace)
	logger := p.newLogger()

	_, _ = fmt.Fprintf(os.Stdout,
		"► creating vCluster %q in namespace %s on host context %s\n",
		clusterName, namespace, p.hostContext,
	)

	err = p.installChart(ctx, opts, globalFlags, clusterName, logger)
	if err != nil {
		return fmt.Errorf(
			"create vCluster via Helm: %w", p.cleanupFailedInstall(ctx, exposure, clusterName, err),
		)
	}

	// From here the cluster can still become healthy after an error, and nothing opens its
	// port again, so the remaining steps keep the exposure. Deletion removes it.

	// Step 3: Wait for the kubeconfig Secret to appear
	_, _ = fmt.Fprintln(os.Stdout, "► waiting for vCluster kubeconfig secret")

	kubeconfigData, err := p.waitForKubeconfigSecret(ctx, clusterName, namespace)
	if err != nil {
		p.dumpNestedVClusterFailureDiagnostics(ctx, namespace)

		return fmt.Errorf("get kubeconfig secret: %w", err)
	}

	// Step 4: Rewrite kubeconfig to point at the stable exposure address.
	contextName := KubernetesContextName(clusterName)

	rewrittenKubeconfig, err := rewriteVClusterKubeconfig(
		kubeconfigData, exposure.ServerURL(), clusterName,
	)
	if err != nil {
		return fmt.Errorf("rewrite vCluster kubeconfig: %w", err)
	}

	// Step 5: Verify the saved endpoint is ready before publishing its kubeconfig.
	_, _ = fmt.Fprintln(os.Stdout, "► waiting for vCluster API server")

	err = mergeReadyVClusterKubeconfig(
		ctx, p.kubeconfigPath, rewrittenKubeconfig, vclusterWaitInterval, vclusterReadyTimeout(),
	)
	if err != nil {
		p.dumpNestedVClusterFailureDiagnostics(ctx, namespace)

		return fmt.Errorf("publish vCluster kubeconfig: %w", err)
	}

	_, _ = fmt.Fprintf(os.Stdout, "✓ vCluster %q ready (context: %s)\n", clusterName, contextName)

	return nil
}
