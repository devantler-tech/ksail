package clusterprovisioner

import (
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	kindconfigmanager "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/kind"
	kubernetesprovider "github.com/devantler-tech/ksail/v7/pkg/svc/provider/kubernetes"
	kindprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/kind"
	kubeadmhetznerprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/kubeadmhetzner"
	"sigs.k8s.io/kind/pkg/apis/config/v1alpha4"
)

// maxKindNodes is far more than one Docker host can run. The limit keeps a mistyped number, which
// can also come from the environment, from filling the memory with nodes.
const maxKindNodes = 1000

// ErrTooManyKindNodes is returned when a Kind cluster asks for more nodes than KSail creates.
var ErrTooManyKindNodes = errors.New("too many nodes for a Kind cluster")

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

	removeScaffoldedMirrorMounts(kindConfig, kindconfigmanager.ResolveMirrorsDir(cluster))

	// Apply node count overrides from CLI flags / cluster-level config.
	applyKindNodeCounts(
		kindConfig,
		cluster.Spec.Cluster.ControlPlanes,
		cluster.Spec.Cluster.Workers,
	)

	// Enable the MutatingAdmissionPolicy feature gate / v1beta1 admissionregistration
	// API only for Calico, whose v3.30+ CRD chart ships MutatingAdmissionPolicy
	// resources. Enabling it elsewhere makes other components (e.g. Kyverno) attempt to
	// use the API and fail.
	if cluster.Spec.Cluster.CNI == v1alpha1.CNICalico {
		kindconfigmanager.ApplyAPIServerFeatureGates(kindConfig)
	}

	// Apply kubelet certificate rotation patches when metrics-server is enabled.
	// This must happen AFTER applyKindNodeCounts since that function may replace the nodes slice.
	if cluster.Spec.Cluster.MetricsServer == v1alpha1.MetricsServerEnabled {
		kindconfigmanager.ApplyKubeletCertRotationPatches(kindConfig)
	}

	// Apply containerd image verifier plugin patch when image verification is enabled.
	if cluster.Spec.Cluster.ImageVerification == v1alpha1.ImageVerificationEnabled {
		kindconfigmanager.ApplyImageVerificationPatches(kindConfig)
	}

	// Apply containerd CDI patch when CDI is enabled.
	cdiVal := cluster.Spec.Cluster.CDI.EffectiveValue(
		cluster.Spec.Cluster.Distribution, cluster.Spec.Cluster.Provider,
	)
	if cdiVal == v1alpha1.CDIEnabled {
		kindconfigmanager.ApplyCDIPatches(kindConfig)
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

// applyKindNodeCounts applies node count overrides from CLI flags / cluster-level
// config to the Kind config. Enables --control-planes and --workers CLI flags to
// override the number of nodes in kind.yaml at runtime. The nodes that stay keep their settings.
func applyKindNodeCounts(kindConfig *v1alpha4.Cluster, controlPlanes, workers int32) {
	if controlPlanes <= 0 && workers <= 0 {
		return
	}

	targetCP := int(controlPlanes)
	if targetCP <= 0 {
		targetCP = 1 // default to 1 control-plane
	}

	targetWorkers := max(int(workers), 0)

	kindConfig.Nodes = append(
		nodesOfRole(kindConfig.Nodes, v1alpha4.ControlPlaneRole, targetCP),
		nodesOfRole(kindConfig.Nodes, v1alpha4.WorkerRole, targetWorkers)...,
	)
}

// containerdRegistryDir is where containerd reads how to reach each registry.
const containerdRegistryDir = "/etc/containerd/certs.d/"

// nodesOfRole returns count nodes of the role: first the ones from kind.yaml with their settings
// (#9277), then plain ones. All run the image KSail is tested with, not one from the file: update
// takes the running version from this config, so with an older image in the file it would recreate
// the cluster on every run.
func nodesOfRole(configured []v1alpha4.Node, role v1alpha4.NodeRole, count int) []v1alpha4.Node {
	var nodes []v1alpha4.Node

	for _, node := range configured {
		// Kind reads a node without a role as a control plane.
		if node.Role == "" {
			node.Role = v1alpha4.ControlPlaneRole
		}

		if node.Role != role || len(nodes) == count {
			continue
		}

		node.Image = kindconfigmanager.DefaultKindNodeImage
		node.ExtraMounts = withNeededMounts(node.ExtraMounts, configured, role)
		nodes = append(nodes, node)
	}

	for len(nodes) < count {
		nodes = append(nodes, v1alpha4.Node{
			Role:        role,
			Image:       kindconfigmanager.DefaultKindNodeImage,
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
// one. Registry mounts from anywhere else are the user's own and stay.
func removeScaffoldedMirrorMounts(kindConfig *v1alpha4.Cluster, mirrorsDir string) {
	isScaffolded := func(mount v1alpha4.Mount) bool {
		host, isRegistry := strings.CutPrefix(mount.ContainerPath, containerdRegistryDir)
		if !isRegistry {
			return false
		}

		// The folder may have been moved since init wrote the default one.
		for _, dir := range []string{mirrorsDir, kindconfigmanager.DefaultMirrorsDir} {
			// Init resolved the folder, so its path holds no "." or "..".
			dir = strings.ReplaceAll(filepath.ToSlash(filepath.Clean(dir)), "../", "")
			if strings.HasSuffix(filepath.ToSlash(mount.HostPath), path.Join("/", dir, host)) {
				return true
			}
		}

		return false
	}

	for i := range kindConfig.Nodes {
		kindConfig.Nodes[i].ExtraMounts = slices.DeleteFunc(
			kindConfig.Nodes[i].ExtraMounts, isScaffolded,
		)
	}
}
