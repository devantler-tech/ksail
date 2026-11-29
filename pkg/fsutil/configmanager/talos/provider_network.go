package talos

import (
	"fmt"
	"net/netip"
	"slices"
	"strings"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	talosconfig "github.com/siderolabs/talos/pkg/machinery/config"
)

// WithProviderNetworks applies the provider's authoritative networks: the
// Kubernetes provider's nested pod and service networks, and the Hetzner
// provider's private node network. Other providers retain their distribution
// configuration unchanged.
func (c *Configs) WithProviderNetworks(cluster *v1alpha1.Cluster) (*Configs, error) {
	switch cluster.Spec.Cluster.Provider {
	case v1alpha1.ProviderKubernetes:
		return c.withNestedNetworks(cluster)
	case v1alpha1.ProviderHetzner:
		return c.withPrivateNodeNetwork(v1alpha1.HetznerNetworkCIDR(cluster.Spec))
	case v1alpha1.ProviderDocker, v1alpha1.ProviderOmni, v1alpha1.ProviderAWS,
		v1alpha1.ProviderGCP, v1alpha1.ProviderAzure:
		return c, nil
	default:
		return c, nil
	}
}

func (c *Configs) withNestedNetworks(cluster *v1alpha1.Cluster) (*Configs, error) {
	network := cluster.Spec.Provider.Kubernetes
	podCIDR, serviceCIDR := network.PodCIDR, network.ServiceCIDR

	if podCIDR == "" {
		podCIDR = v1alpha1.DefaultKubernetesPodCIDR
	}

	if serviceCIDR == "" {
		serviceCIDR = v1alpha1.DefaultKubernetesServiceCIDR
	}

	return c.WithKubernetesNetwork(podCIDR, serviceCIDR)
}

// withPrivateNodeNetwork pins the kubelet node IP and the etcd advertised
// address to the private network the nodes share.
//
// Without it, Talos takes each node's numerically lowest routed address. That is
// the private one only while the node's public IPv4 sorts above the private
// range: a node given, say, 2.31.x.x registers its public address with
// Kubernetes and etcd, whose ports the firewalls close to the internet, so it
// can never join the other members.
//
// A role whose patches already select addresses keeps that selection: Talos
// appends to these lists, so adding the network would widen it.
func (c *Configs) withPrivateNodeNetwork(networkCIDR string) (*Configs, error) {
	_, err := netip.ParsePrefix(networkCIDR)
	if err != nil {
		return nil, fmt.Errorf("invalid private node network CIDR: %w", err)
	}

	patches := slices.Concat(
		privateNodeIPPatches(c.ControlPlane(), PatchScopeControlPlane, networkCIDR),
		privateEtcdPatches(c.ControlPlane(), networkCIDR),
		privateNodeIPPatches(c.Worker(), PatchScopeWorker, networkCIDR),
	)
	if len(patches) == 0 {
		return c, nil
	}

	return c.regenerate(func(params *regenParams) error {
		params.patches = slices.Concat(c.patches, patches)

		return c.preserveSecrets(params)
	})
}

func privateNodeIPPatches(
	node talosconfig.Provider,
	scope PatchScope,
	networkCIDR string,
) []Patch {
	if node == nil || len(nodeIPValidSubnets(node)) > 0 {
		return nil
	}

	var subnets strings.Builder
	for _, subnet := range privateNodeIPSubnets(node, networkCIDR) {
		fmt.Fprintf(&subnets, "        - %q\n", subnet)
	}

	return []Patch{{
		Path:  "ksail-private-node-ip",
		Scope: scope,
		Content: []byte(
			"machine:\n  kubelet:\n    nodeIP:\n      validSubnets:\n" + subnets.String(),
		),
	}}
}

// privateNodeIPSubnets selects one subnet per service network family, in the
// order the service networks list them: Talos takes the node's primary address
// from the first. The private network is IPv4 only, so an IPv6 service network
// still takes the node's IPv6 address from any routed one, as Talos does on its
// own.
func privateNodeIPSubnets(node talosconfig.Provider, networkCIDR string) []string {
	var subnets []string

	if network := node.K8sNetworkConfig(); network != nil {
		for _, cidr := range network.ServiceCIDRs() {
			subnet := "::/0"
			if cidr.Addr().Is4() {
				subnet = networkCIDR
			}

			if !slices.Contains(subnets, subnet) {
				subnets = append(subnets, subnet)
			}
		}
	}

	if len(subnets) == 0 {
		return []string{networkCIDR}
	}

	return subnets
}

func privateEtcdPatches(node talosconfig.Provider, networkCIDR string) []Patch {
	if node == nil || len(node.Cluster().Etcd().AdvertisedSubnets()) > 0 {
		return nil
	}

	return []Patch{{
		Path:  "ksail-private-etcd-address",
		Scope: PatchScopeControlPlane,
		Content: fmt.Appendf(
			nil, "cluster:\n  etcd:\n    advertisedSubnets:\n      - %q\n", networkCIDR,
		),
	}}
}

// nodeIPValidSubnets returns the subnets the config selects the kubelet node IP
// from, or nil when it leaves the choice to Talos.
func nodeIPValidSubnets(node talosconfig.Provider) []string {
	nodeConfig := node.K8sNodeConfig()
	if nodeConfig == nil || nodeConfig.NodeIP() == nil {
		return nil
	}

	return nodeConfig.NodeIP().ValidSubnets()
}
