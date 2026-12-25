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

// recordControlPlaneAddresses remembers the addresses of the control planes in nodes
// for endpointCertSANs. Every rebuild of a node config lists the nodes first.
func (p *Provisioner) recordControlPlaneAddresses(nodes []nodeWithRole) {
	addresses := make([]string, 0, len(nodes))

	for _, node := range nodes {
		if node.Role == RoleControlPlane {
			addresses = append(addresses, node.IP)
		}
	}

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

	grafted, err := desired.PatchV1Alpha1(func(cfg *v1alpha1.Config) error {
		if cfg.MachineConfig != nil && runningRaw.MachineConfig != nil {
			cfg.MachineConfig.MachineCertSANs = keepEndpointSANs(
				cfg.MachineConfig.MachineCertSANs,
				runningRaw.MachineConfig.MachineCertSANs,
				endpointSANs,
			)
		}

		graftClusterAPIServerCertSANs(cfg.ClusterConfig, runningRaw.ClusterConfig, endpointSANs)

		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("graft endpoint certificate SANs: %w", err)
	}

	runningServer := kubeAPIServerConfigDocument(running)
	if runningServer == nil {
		return grafted, nil
	}

	if kubeAPIServerConfigDocument(grafted) == nil {
		return addEndpointSANsDocument(grafted, runningServer, endpointSANs)
	}

	grafted, err = taloscontainer.PatchDocument(
		grafted,
		func(server *k8s.KubeAPIServerConfigV1Alpha1) error {
			server.PodCertExtraSANs = keepEndpointSANs(
				server.PodCertExtraSANs, runningServer.PodCertExtraSANs, endpointSANs,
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
	desired, running *v1alpha1.ClusterConfig,
	endpointSANs []string,
) {
	if desired == nil || running == nil || running.APIServerConfig == nil {
		return
	}

	var current []string
	if desired.APIServerConfig != nil {
		current = desired.APIServerConfig.ExtraCertSANs
	}

	kept := keepEndpointSANs(current, running.APIServerConfig.ExtraCertSANs, endpointSANs)
	if len(kept) == len(current) {
		return
	}

	if desired.APIServerConfig == nil {
		desired.APIServerConfig = &v1alpha1.APIServerConfig{}
	}

	desired.APIServerConfig.ExtraCertSANs = kept
}

// addEndpointSANsDocument adds the KubeAPIServerConfig document that holds the endpoint
// SANs of a Talos 1.14 worker. Workers have no such document of their own: the reconcile
// writes the SANs to every node. Whatever else the running one holds is not kept.
func addEndpointSANsDocument(
	desired talosconfig.Provider,
	running *k8s.KubeAPIServerConfigV1Alpha1,
	endpointSANs []string,
) (talosconfig.Provider, error) {
	kept := keepEndpointSANs(nil, running.PodCertExtraSANs, endpointSANs)
	if len(kept) == 0 {
		return desired, nil
	}

	server := k8s.NewKubeAPIServerConfigV1Alpha1()
	server.PodCertExtraSANs = kept

	grafted, err := taloscontainer.New(append(slices.Clone(desired.Documents()), server)...)
	if err != nil {
		return nil, fmt.Errorf("add KubeAPIServerConfig endpoint SANs: %w", err)
	}

	return grafted, nil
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
// them, so without this the next one would report the template as changed. A stored
// template that cannot be read is left to the comparison, which reports it.
func (p *Provisioner) keepTemplateEndpointSANs(
	existing *corev1.Secret,
	pools []AutoscalerPoolConfig,
) []AutoscalerPoolConfig {
	if !p.floatingIPEnabled() {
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

	grafted, err := graftEndpointCertSANs(desired, stored, p.endpointCertSANs(stored))
	if err != nil {
		return nil, err
	}

	rendered, err := grafted.Bytes()
	if err != nil {
		return nil, fmt.Errorf("render worker template: %w", err)
	}

	return rendered, nil
}
