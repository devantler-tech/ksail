package clusterprovisioner

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	kindconfigmanager "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/kind"
	"github.com/devantler-tech/ksail/v7/pkg/notify"
	kubernetesprovider "github.com/devantler-tech/ksail/v7/pkg/svc/provider/kubernetes"
	kindprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/kind"
	kubeadmhetznerprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/kubeadmhetzner"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/registry"
	"sigs.k8s.io/kind/pkg/apis/config/defaults"
	"sigs.k8s.io/kind/pkg/apis/config/v1alpha4"
)

// maxKindNodes is far more than one Docker host can run. The limit keeps a mistyped number, which
// can also come from the environment, from filling the memory with nodes.
const maxKindNodes = 1000

// ErrTooManyKindNodes is returned when a Kind cluster asks for more nodes than KSail creates.
var ErrTooManyKindNodes = errors.New("too many nodes for a Kind cluster")

// ErrNestedOIDCCAFile is returned when a nested Vanilla cluster asks for the certificate of an OIDC
// issuer. The nested nodes can't read a file on the user's machine.
var ErrNestedOIDCCAFile = errors.New(
	"spec.cluster.oidc.caFile is not supported for a Vanilla cluster on the Kubernetes provider; " +
		"use an issuer with a publicly trusted certificate",
)

func (f DefaultFactory) createKindProvisioner(
	cluster *v1alpha1.Cluster,
) (Provisioner, any, error) {
	// Hetzner provider: native kubeadm (upstream Kubernetes) on Hetzner Cloud
	// servers — the Vanilla distribution's server implementation, mirroring the
	// k3s × Hetzner path; see the kubeadmhetzner package. It needs no Kind
	// config, so it dispatches before the Kind-config requirement below.
	if cluster.Spec.Cluster.Provider == v1alpha1.ProviderHetzner {
		return createKubeadmHetznerProvisioner(cluster)
	}

	kindConfig, err := f.checkedKindConfig(cluster)
	if err != nil {
		return nil, nil, err
	}

	logWriter := f.LogWriter
	if logWriter == nil {
		logWriter = os.Stderr
	}

	removeScaffoldedMirrorMounts(
		kindConfig,
		kindconfigmanager.ResolveMirrorsDir(cluster),
		logWriter,
	)

	// Apply node count overrides from CLI flags / cluster-level config. Update can only read the
	// version of nested nodes from this config, so they always get the default image: with an image
	// from kind.yaml, update would recreate the cluster on every run.
	applyKindNodeCounts(
		kindConfig,
		cluster.Spec.Cluster.ControlPlanes,
		cluster.Spec.Cluster.Workers,
		cluster.Spec.Cluster.Provider != v1alpha1.ProviderKubernetes,
	)

	err = applyKindFeatures(kindConfig, cluster)
	if err != nil {
		return nil, nil, err
	}

	// Kubernetes provider: run Kind inside a DinD pod on the host cluster
	if cluster.Spec.Cluster.Provider == v1alpha1.ProviderKubernetes {
		return f.createKindKubernetesProvisioner(cluster, kindConfig)
	}

	provisioner, err := kindprovisioner.CreateProvisioner(
		kindConfig,
		cluster.Spec.Cluster.Connection.Kubeconfig,
	)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create Kind provisioner: %w", err)
	}

	if f.ComponentDetector != nil {
		provisioner.WithComponentDetector(f.ComponentDetector)
	}

	return provisioner, kindConfig, nil
}

// createKubeadmHetznerProvisioner creates a native-kubeadm-on-Hetzner provisioner —
// the Vanilla distribution's Hetzner (server) implementation. It resolves the node
// counts from the cluster spec and the Kubernetes release from the Vanilla default
// (see kubeadmInstallVersion), then builds the provisioner, which constructs the
// Hetzner provider from the cluster's Hetzner options. It is the kubeadm sibling of
// createK3sHetznerProvisioner.
func createKubeadmHetznerProvisioner(cluster *v1alpha1.Cluster) (Provisioner, any, error) {
	controlPlanes := int(cluster.Spec.Cluster.ControlPlanes)
	if controlPlanes <= 0 {
		controlPlanes = 1
	}

	provisioner, err := kubeadmhetznerprovisioner.NewProvisioner(
		cluster.Name,
		cluster.Spec.Cluster.Connection.Kubeconfig,
		kubeadmInstallVersion(),
		controlPlanes,
		int(cluster.Spec.Cluster.Workers),
		v1alpha1.ApplyHetznerDefaults(cluster.Spec.Provider.Hetzner),
	)
	if err != nil {
		return nil, nil, fmt.Errorf("create kubeadm Hetzner provisioner: %w", err)
	}

	// Wire the hub for the operator's Connector capability (nil outside a pod —
	// the CLI flow publishes nothing).
	provisioner.Hub, provisioner.HubNamespace = connectorHub()

	return provisioner, nil, nil
}

// kubeadmInstallVersion returns the default Kubernetes release the kubeadm × Hetzner
// nodes install, in the "vMAJOR.MINOR.PATCH" form kubeadm's package-repository
// selection requires. The Vanilla distribution's Kubernetes version is defined by the
// Dependabot-tracked Kind node image (kindconfigmanager.DefaultKindNodeImage, e.g.
// "kindest/node:v1.36.1@sha256:..."); the kubeadm × Hetzner path installs the same
// release so a Vanilla cluster runs the same Kubernetes version whether it lands on
// Docker (Kind) or Hetzner (kubeadm). It is the kubeadm sibling of k3sInstallVersion.
func kubeadmInstallVersion() string {
	image := kindconfigmanager.DefaultKindNodeImage
	// Strip an optional "@sha256:..." digest, then take the tag after the final ":".
	if at := strings.IndexByte(image, '@'); at != -1 {
		image = image[:at]
	}

	if colon := strings.LastIndexByte(image, ':'); colon != -1 {
		return image[colon+1:]
	}

	return image
}

// createKindKubernetesProvisioner creates a Kind provisioner that runs inside
// a DinD pod on a host Kubernetes cluster.
func (f DefaultFactory) createKindKubernetesProvisioner(
	cluster *v1alpha1.Cluster,
	kindConfig *v1alpha4.Cluster,
) (Provisioner, any, error) {
	opts := cluster.Spec.Provider.Kubernetes

	// Use kindConfig.Name — it's set by the cluster name override,
	// while cluster.Name may be empty with --name flag.
	clusterName := kindConfig.Name

	hostClient, restConfig, dynClient, k8sProvider, err := buildKubernetesInfra(opts)
	if err != nil {
		return nil, nil, err
	}

	// Configure Kind for DinD: API server must bind to all interfaces
	// and use a fixed port so it's accessible from outside the DinD container.
	applyKindDinDNetworking(kindConfig)
	applyNestedKindRanges(kindConfig, opts)

	provisioner, err := kindprovisioner.NewKubernetesProvisioner(
		kindprovisioner.KubernetesProvisionerConfig{
			DinDProvisionerConfig: buildDinDProvisionerConfig(
				cluster, opts, hostClient, restConfig, dynClient, k8sProvider, clusterName,
			),
			KindConfig:    kindConfig,
			HostContext:   HostOptions(opts).ConfiguredContext(),
			APIServerPort: kubernetesprovider.DinDAPIServerPort,
		},
	)
	if err != nil {
		return nil, nil, fmt.Errorf("create Kind Kubernetes provisioner: %w", err)
	}

	if f.ComponentDetector != nil {
		provisioner.WithComponentDetector(f.ComponentDetector)
	}

	return provisioner, kindConfig, nil
}

// applyKindDinDNetworking configures Kind networking for DinD execution.
// The API server must bind to 0.0.0.0 (all interfaces) so it's accessible
// from outside the DinD container. A fixed port (6443) is used instead of
// a random port to enable deterministic port mapping. The certSANs patch
// ensures the API server TLS certificate includes 127.0.0.1 and localhost,
// which are needed when accessing the API via port-forward.
func applyKindDinDNetworking(kindConfig *v1alpha4.Cluster) {
	kindConfig.Networking.APIServerAddress = "0.0.0.0"
	kindConfig.Networking.APIServerPort = kubernetesprovider.DinDAPIServerPort

	// Add certSANs to all control-plane nodes so the API server cert
	// is valid for 127.0.0.1 (port-forward) and localhost.
	certSANsPatch := `kind: ClusterConfiguration
apiServer:
  certSANs:
  - "127.0.0.1"
  - "localhost"
  - "0.0.0.0"`

	for i, node := range kindConfig.Nodes {
		if node.Role == v1alpha4.ControlPlaneRole {
			kindConfig.Nodes[i].KubeadmConfigPatches = append(
				kindConfig.Nodes[i].KubeadmConfigPatches,
				certSANsPatch,
			)
		}
	}
	// If no nodes are defined, add one with the patch
	if len(kindConfig.Nodes) == 0 {
		kindConfig.Nodes = []v1alpha4.Node{
			{
				Role:                 v1alpha4.ControlPlaneRole,
				KubeadmConfigPatches: []string{certSANsPatch},
			},
		}
	}
}

// applyNestedKindRanges gives a nested Kind cluster the provider's pod and service ranges.
// With Kind's own pod range, which most host clusters use too, the first nested pod gives the nested
// node the address of the host's pod gateway. That is where requests to the exposed API come from, and
// the kernel drops requests that seem to come from the node itself (#9544).
// The provider's ranges are IPv4, so an IPv6 or dual-stack cluster keeps the ranges from its config.
func applyNestedKindRanges(kindConfig *v1alpha4.Cluster, opts v1alpha1.OptionsKubernetes) {
	family := kindConfig.Networking.IPFamily
	if family != "" && family != v1alpha4.IPv4Family {
		return
	}

	kindConfig.Networking.PodSubnet = cmp.Or(opts.PodCIDR, v1alpha1.DefaultKubernetesPodCIDR)
	kindConfig.Networking.ServiceSubnet = cmp.Or(
		opts.ServiceCIDR, v1alpha1.DefaultKubernetesServiceCIDR,
	)
}

// checkedKindConfig returns the Kind config. It is an error when there is none, or when the spec asks
// for more nodes than maxKindNodes.
func (f DefaultFactory) checkedKindConfig(cluster *v1alpha1.Cluster) (*v1alpha4.Cluster, error) {
	if f.DistributionConfig.Kind == nil {
		return nil, fmt.Errorf(
			"kind config is required for Vanilla distribution: %w",
			ErrMissingDistributionConfig,
		)
	}

	spec := cluster.Spec.Cluster
	for _, count := range []int32{spec.ControlPlanes, spec.Workers} {
		if count > maxKindNodes {
			return nil, fmt.Errorf(
				"%w: %d, the limit is %d control planes and %d workers",
				ErrTooManyKindNodes, count, maxKindNodes, maxKindNodes,
			)
		}
	}

	return f.DistributionConfig.Kind, nil
}

// applyKindFeatures adds the settings that the chosen components need. It must run after
// applyKindNodeCounts, which can replace the nodes.
func applyKindFeatures(kindConfig *v1alpha4.Cluster, cluster *v1alpha1.Cluster) error {
	spec := cluster.Spec.Cluster

	// Enable the MutatingAdmissionPolicy feature gate / v1beta1 admissionregistration
	// API only for Calico, whose v3.30+ CRD chart ships MutatingAdmissionPolicy
	// resources. Enabling it elsewhere makes other components (e.g. Kyverno) attempt to
	// use the API and fail.
	if spec.CNI == v1alpha1.CNICalico {
		kindconfigmanager.ApplyAPIServerFeatureGates(kindConfig)
	}

	// Apply kubelet certificate rotation patches when metrics-server is enabled.
	if spec.MetricsServer == v1alpha1.MetricsServerEnabled {
		kindconfigmanager.ApplyKubeletCertRotationPatches(kindConfig)
	}

	// Apply containerd image verifier plugin patch when image verification is enabled.
	if spec.ImageVerification == v1alpha1.ImageVerificationEnabled {
		kindconfigmanager.ApplyImageVerificationPatches(kindConfig)
	}

	// Apply containerd CDI patch when CDI is enabled.
	if spec.CDI.EffectiveValue(spec.Distribution, spec.Provider) == v1alpha1.CDIEnabled {
		kindconfigmanager.ApplyCDIPatches(kindConfig)
	}

	return applyKindOIDC(kindConfig, cluster)
}

// applyKindOIDC tells the API server which OIDC provider to trust, also when kind.yaml doesn't.
// Without it, the sign-in works and the API server refuses the token (#9547).
func applyKindOIDC(kindConfig *v1alpha4.Cluster, cluster *v1alpha1.Cluster) error {
	oidc := &cluster.Spec.Cluster.OIDC
	nested := cluster.Spec.Cluster.Provider == v1alpha1.ProviderKubernetes

	if nested && oidc.Enabled() && oidc.CAFile != "" {
		return ErrNestedOIDCCAFile
	}

	err := kindconfigmanager.ApplyOIDCPatches(kindConfig, oidc)
	if err != nil {
		return fmt.Errorf("configure OIDC for the API server: %w", err)
	}

	return nil
}

// applyKindNodeCounts applies node count overrides from CLI flags / cluster-level
// config to the Kind config. Enables --control-planes and --workers CLI flags to
// override the number of nodes in kind.yaml at runtime. The nodes that stay keep their settings.
// With keepImage, all nodes get the image of the first node in the config: update sets it there
// before it recreates a cluster (#9283).
func applyKindNodeCounts(
	kindConfig *v1alpha4.Cluster,
	controlPlanes, workers int32,
	keepImage bool,
) {
	if controlPlanes <= 0 && workers <= 0 {
		return
	}

	targetCP := int(controlPlanes)
	if targetCP <= 0 {
		targetCP = 1 // default to 1 control-plane
	}

	targetWorkers := max(int(workers), 0)

	image := kindconfigmanager.DefaultKindNodeImage
	if keepImage && len(kindConfig.Nodes) > 0 {
		image = nodeImage(kindConfig.Nodes[0])
	}

	kindConfig.Nodes = append(
		nodesOfRole(kindConfig.Nodes, v1alpha4.ControlPlaneRole, targetCP, image),
		nodesOfRole(kindConfig.Nodes, v1alpha4.WorkerRole, targetWorkers, image)...,
	)
}

// containerdRegistryDir is where containerd reads how to reach each registry.
const containerdRegistryDir = "/etc/containerd/certs.d/"

// nodeImage returns the image set for the node, or the one KSail is tested with. Loading a file
// without an image fills in Kind's own default, which is not a choice the user made.
func nodeImage(node v1alpha4.Node) string {
	if node.Image == "" || node.Image == defaults.Image {
		return kindconfigmanager.DefaultKindNodeImage
	}

	return node.Image
}

// nodesOfRole returns count nodes of the role: first the ones from kind.yaml with their settings
// (#9277), then plain ones. All run the given image.
func nodesOfRole(
	configured []v1alpha4.Node,
	role v1alpha4.NodeRole,
	count int,
	image string,
) []v1alpha4.Node {
	var nodes []v1alpha4.Node

	for _, node := range configured {
		// Kind reads a node without a role as a control plane.
		if node.Role == "" {
			node.Role = v1alpha4.ControlPlaneRole
		}

		if node.Role != role || len(nodes) == count {
			continue
		}

		node.Image = image
		node.ExtraMounts = withNeededMounts(node.ExtraMounts, configured, role)
		nodes = append(nodes, node)
	}

	for len(nodes) < count {
		nodes = append(nodes, v1alpha4.Node{
			Role:        role,
			Image:       image,
			ExtraMounts: withNeededMounts(nil, configured, role),
		})
	}

	return nodes
}

// withNeededMounts adds the mounts from the other nodes in kind.yaml that a node cannot do without:
// how to reach a registry, because KSail does not configure one that is mounted on any node, and for a
// control plane the certificate of the OIDC issuer, because kubeadm gives every API server its path.
func withNeededMounts(
	mounts []v1alpha4.Mount,
	configured []v1alpha4.Node,
	role v1alpha4.NodeRole,
) []v1alpha4.Mount {
	result := slices.Clone(mounts)

	for _, node := range configured {
		for _, mount := range node.ExtraMounts {
			needed := strings.HasPrefix(mount.ContainerPath+"/", containerdRegistryDir) ||
				(role == v1alpha4.ControlPlaneRole &&
					mount.ContainerPath == v1alpha1.OIDCCAContainerPath)

			if needed && !slices.ContainsFunc(result, func(known v1alpha4.Mount) bool {
				return known.ContainerPath == mount.ContainerPath
			}) {
				result = append(result, mount)
			}
		}
	}

	return result
}

// removeScaffoldedMirrorMounts drops the registry mounts that "ksail project init" writes into
// kind.yaml. They hold a path on the machine where init ran, and an address without the cluster's
// name. KSail configures those registries itself once the nodes run, which it skips for a mounted
// one. Every other registry mount is the user's own and stays.
func removeScaffoldedMirrorMounts(
	kindConfig *v1alpha4.Cluster,
	mirrorsDir string,
	writer io.Writer,
) {
	// The folder may have been moved since init wrote the default one.
	dirs := []string{mirrorsDir, kindconfigmanager.DefaultMirrorsDir}

	warned := make(map[string]struct{})
	removeMount := func(mount v1alpha4.Mount) bool {
		host, isRegistry := strings.CutPrefix(mount.ContainerPath, containerdRegistryDir)
		if !isRegistry || !slices.ContainsFunc(dirs, func(dir string) bool {
			return isScaffoldedMirrorFolder(mount.HostPath, dir, host)
		}) {
			return false
		}

		if _, ok := warned[mount.HostPath]; !ok {
			notify.Warningf(
				writer,
				"Replacing registry mount %q with KSail-managed registry configuration",
				mount.HostPath,
			)
			warned[mount.HostPath] = struct{}{}
		}

		return true
	}

	for i := range kindConfig.Nodes {
		kindConfig.Nodes[i].ExtraMounts = slices.DeleteFunc(
			kindConfig.Nodes[i].ExtraMounts, removeMount,
		)
	}
}

// isScaffoldedMirrorFolder reports whether init wrote the folder of a registry. Its path must end like
// the mirrors folder. The beginning can differ, because init may have run on another machine or before
// the project was moved. A folder of the user can end the same way (#9313), but then it exists here and
// holds something else than init writes.
func isScaffoldedMirrorFolder(folder, mirrorsDir, host string) bool {
	// Init resolved the folder, so its path holds no "." or "..".
	end := strings.ReplaceAll(filepath.ToSlash(filepath.Clean(mirrorsDir)), "../", "")
	if !strings.HasSuffix(filepath.ToSlash(folder), path.Join("/", end, host)) {
		return false
	}

	// In the project's own folder, KSail also reads a file that the user changed.
	// Kind reads a relative path from the working directory too.
	own, ownErr := filepath.Abs(filepath.Join(".", mirrorsDir, host))

	absolute, err := filepath.Abs(folder)
	if ownErr == nil && err == nil && own == absolute {
		return true
	}

	return !registry.HasOtherHostsConfig(folder, host)
}
