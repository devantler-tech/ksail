package talosprovisioner

import (
	"fmt"
	"slices"

	talosconfig "github.com/siderolabs/talos/pkg/machinery/config"
	"github.com/siderolabs/talos/pkg/machinery/config/configloader"
	taloscontainer "github.com/siderolabs/talos/pkg/machinery/config/container"
	"github.com/siderolabs/talos/pkg/machinery/config/types/k8s"
	"github.com/siderolabs/talos/pkg/machinery/config/types/v1alpha1"
	corev1 "k8s.io/api/core/v1"
)

// recordControlPlanes remembers the cluster and the addresses of the control planes in
// nodes, for endpointCertSANs and kubernetesEndpoint. Every rebuild of a node config and
// every version check lists the nodes first.
func (p *Provisioner) recordControlPlanes(clusterName string, nodes []nodeWithRole) {
	addresses := make([]string, 0, len(nodes))

	for _, node := range nodes {
		if node.Role == RoleControlPlane {
			addresses = append(addresses, node.IP)
		}
	}

	p.controlPlaneCluster = clusterName
	p.controlPlaneAddresses = addresses
}

// endpointCertSANs returns the certificate SANs the floating-IP reconcile writes: the
// floating IP, which is the endpoint a reconciled node runs, and the control planes'
// own addresses. It returns nil when the cluster has no floating IP or an update is
// removing it.
func (p *Provisioner) endpointCertSANs(running talosconfig.Provider) []string {
	if !p.floatingIPEnabled() || p.revertFloatingIPEndpoint {
		return nil
	}

	endpoint := clusterEndpointHostname(running)
	if endpoint == "" {
		return nil
	}

	return append([]string{endpoint}, p.controlPlaneAddresses...)
}

// graftEndpointCertSANs keeps the endpoint SANs a node already runs. Only the reconcile
// renders them, so a config rebuilt by an ordinary update lacks them, and pushing it
// would take them out of the API server's certificate again (ksail#8889). A node that
// runs without them does not get them: that would change its API server for nothing.
func graftEndpointCertSANs(
	desired, running talosconfig.Provider,
	endpointSANs []string,
) (talosconfig.Provider, error) {
	runningRaw := running.RawV1Alpha1()
	if len(endpointSANs) == 0 || runningRaw == nil {
		return desired, nil
	}

	// Talos refuses cluster.apiServer next to the 1.14 document, so the names go where the
	// desired config keeps them. A worker of that format has no place for them.
	multiDocument := hasKubeNodeConfig(desired) || kubeAPIServerConfigDocument(desired) != nil
	runningSANs := runningAPIServerCertSANs(running)

	grafted, err := desired.PatchV1Alpha1(func(cfg *v1alpha1.Config) error {
		if cfg.MachineConfig != nil && runningRaw.MachineConfig != nil {
			cfg.MachineConfig.MachineCertSANs = keepEndpointSANs(
				cfg.MachineConfig.MachineCertSANs,
				runningRaw.MachineConfig.MachineCertSANs,
				endpointSANs,
			)
		}

		if !multiDocument {
			graftClusterAPIServerCertSANs(cfg.ClusterConfig, runningSANs, endpointSANs)
		}

		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("graft endpoint certificate SANs: %w", err)
	}

	if kubeAPIServerConfigDocument(grafted) == nil {
		return grafted, nil
	}

	grafted, err = taloscontainer.PatchDocument(
		grafted,
		func(server *k8s.KubeAPIServerConfigV1Alpha1) error {
			server.PodCertExtraSANs = keepEndpointSANs(
				server.PodCertExtraSANs, runningSANs, endpointSANs,
			)

			return nil
		},
	)
	if err != nil {
		return nil, fmt.Errorf("graft KubeAPIServerConfig endpoint SANs: %w", err)
	}

	return grafted, nil
}

// graftClusterAPIServerCertSANs keeps the endpoint SANs in cluster.apiServer, where
// contracts before Talos 1.14 carry them. A worker renders that section only for them.
//
//nolint:staticcheck // the legacy v1alpha1 section is where those contracts keep the SANs
func graftClusterAPIServerCertSANs(
	desired *v1alpha1.ClusterConfig,
	runningSANs, endpointSANs []string,
) {
	if desired == nil {
		return
	}

	var current []string
	if desired.APIServerConfig != nil {
		current = desired.APIServerConfig.ExtraCertSANs
	}

	kept := keepEndpointSANs(current, runningSANs, endpointSANs)
	if slices.Equal(kept, current) {
		return
	}

	if desired.APIServerConfig == nil {
		desired.APIServerConfig = &v1alpha1.APIServerConfig{}
	}

	desired.APIServerConfig.ExtraCertSANs = kept
}

// runningAPIServerCertSANs returns the extra API server SANs a node runs, in either format.
//
//nolint:staticcheck // the legacy v1alpha1 section is where contracts before 1.14 keep them
func runningAPIServerCertSANs(running talosconfig.Provider) []string {
	if server := kubeAPIServerConfigDocument(running); server != nil {
		return server.PodCertExtraSANs
	}

	raw := running.RawV1Alpha1()
	if raw == nil || raw.ClusterConfig == nil || raw.ClusterConfig.APIServerConfig == nil {
		return nil
	}

	return raw.ClusterConfig.APIServerConfig.ExtraCertSANs
}

func kubeAPIServerConfigDocument(provider talosconfig.Provider) *k8s.KubeAPIServerConfigV1Alpha1 {
	for _, document := range provider.Documents() {
		if server, ok := document.(*k8s.KubeAPIServerConfigV1Alpha1); ok {
			return server
		}
	}

	return nil
}

// keepEndpointSANs returns desired with the endpoint SANs that running carries, in the
// running order so that keeping them is not itself a change. It returns desired as it
// is when there is none to keep.
func keepEndpointSANs(desired, running, endpointSANs []string) []string {
	missing := func(san string) bool {
		return slices.Contains(endpointSANs, san) && !slices.Contains(desired, san)
	}
	if !slices.ContainsFunc(running, missing) {
		return desired
	}

	merged := make([]string, 0, len(running)+len(desired))

	for _, san := range running {
		if slices.Contains(desired, san) || slices.Contains(endpointSANs, san) {
			merged = append(merged, san)
		}
	}

	for _, san := range desired {
		if !slices.Contains(merged, san) {
			merged = append(merged, san)
		}
	}

	return merged
}

// keepTemplateEndpointSANs returns pools with the endpoint SANs their stored worker
// templates carry. The update that reconciles the floating IP stores the template with
// them, so without this the next one would report the template as changed, or write it
// without them. A stored template that cannot be read is replaced.
func (p *Provisioner) keepTemplateEndpointSANs(
	existing *corev1.Secret,
	pools []AutoscalerPoolConfig,
) []AutoscalerPoolConfig {
	// A prepared endpoint is authoritative. Importing the previous worker
	// template's peer addresses here would persist members about to leave.
	if !p.floatingIPEnabled() || p.hasDesiredHetznerFloatingIPEndpoint() {
		return pools
	}

	installed := installedAutoscalerNodeConfigs(existing)
	kept := slices.Clone(pools)

	for index := range kept {
		node, found := installed[kept[index].Name]
		if !found {
			continue
		}

		rendered, err := p.graftTemplateEndpointSANs(kept[index].WorkerConfigYAML, node.CloudInit)
		if err == nil {
			kept[index].WorkerConfigYAML = rendered
		}
	}

	return kept
}

func (p *Provisioner) graftTemplateEndpointSANs(
	desiredYAML []byte,
	storedCloudInit string,
) ([]byte, error) {
	storedYAML, err := decodeAutoscalerCloudInit(storedCloudInit)
	if err != nil {
		return nil, err
	}

	stored, err := configloader.NewFromBytes(storedYAML)
	if err != nil {
		return nil, fmt.Errorf("load stored worker template: %w", err)
	}

	desired, err := configloader.NewFromBytes(desiredYAML)
	if err != nil {
		return nil, fmt.Errorf("load desired worker template: %w", err)
	}

	endpointSANs := p.endpointCertSANs(stored)
	if len(endpointSANs) == 0 {
		return desiredYAML, nil
	}

	grafted, err := graftEndpointCertSANs(desired, stored, endpointSANs)
	if err != nil {
		return nil, err
	}

	rendered, err := grafted.Bytes()
	if err != nil {
		return nil, fmt.Errorf("render worker template: %w", err)
	}

	return rendered, nil
}
