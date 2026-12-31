package talos_test

import (
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/talos"
	talosconfig "github.com/siderolabs/talos/pkg/machinery/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func providerNetworkContracts() []*talosconfig.VersionContract {
	return []*talosconfig.VersionContract{
		talosconfig.TalosVersion1_12,
		talosconfig.TalosVersion1_14,
		talosconfig.TalosVersion1_15,
	}
}

func providerCluster(provider v1alpha1.Provider, networkCIDR string) *v1alpha1.Cluster {
	cluster := &v1alpha1.Cluster{}
	cluster.Spec.Cluster.Provider = provider
	cluster.Spec.Provider.Hetzner.NetworkCIDR = networkCIDR

	return cluster
}

func providerNetworkConfigs(
	t *testing.T,
	contract *talosconfig.VersionContract,
	patches ...talos.Patch,
) *talos.Configs {
	t.Helper()

	configs, err := talos.NewDefaultConfigsWithVersionContractAndPatches(
		"1.35.0", contract, patches,
	)
	require.NoError(t, err)

	return configs
}

// Talos registers a node's numerically lowest address, so a Hetzner node whose
// public IPv4 sorts below the private range joins Kubernetes and etcd over the
// internet, where the firewalls drop its peers (ksail#8628).
func TestConfigs_WithProviderNetworksPinsHetznerNodesToPrivateNetwork(t *testing.T) {
	t.Parallel()

	for _, contract := range providerNetworkContracts() {
		for configured, want := range map[string]string{
			"":              v1alpha1.DefaultHetznerNetworkCIDR,
			"10.42.0.0/16":  "10.42.0.0/16",
			"172.20.0.0/16": "172.20.0.0/16",
		} {
			t.Run(contract.String()+"/"+want, func(t *testing.T) {
				t.Parallel()

				original := providerNetworkConfigs(t, contract)
				updated, err := original.WithProviderNetworks(
					providerCluster(v1alpha1.ProviderHetzner, configured),
				)
				require.NoError(t, err)

				for _, node := range []talosconfig.Provider{updated.ControlPlane(), updated.Worker()} {
					assert.Equal(t, []string{want}, node.K8sNodeConfig().NodeIP().ValidSubnets())
				}

				assert.Equal(
					t,
					[]string{want},
					updated.ControlPlane().EtcdMemberConfig().AdvertisedSubnets(),
				)
				assert.Equal(
					t,
					original.ControlPlane().Machine().Security().Token(),
					updated.ControlPlane().Machine().Security().Token(),
				)

				// Endpoint rewrites during bootstrap must keep the selection.
				rewritten, err := updated.WithEndpoint("203.0.113.7")
				require.NoError(t, err)
				assert.Equal(
					t,
					[]string{want},
					rewritten.ControlPlane().K8sNodeConfig().NodeIP().ValidSubnets(),
				)

				// Applying it again must not widen or duplicate the selection.
				again, err := updated.WithProviderNetworks(
					providerCluster(v1alpha1.ProviderHetzner, configured),
				)
				require.NoError(t, err)
				assert.Same(t, updated, again)
			})
		}
	}
}

func TestConfigs_WithProviderNetworksKeepsPatchedHetznerSelection(t *testing.T) {
	t.Parallel()

	for _, contract := range providerNetworkContracts() {
		t.Run(contract.String(), func(t *testing.T) {
			t.Parallel()

			original := providerNetworkConfigs(
				t, contract,
				talos.Patch{
					Path:  "control-plane",
					Scope: talos.PatchScopeControlPlane,
					Content: []byte(
						"machine:\n  kubelet:\n    nodeIP:\n      validSubnets: [10.9.0.0/24]\n" +
							"cluster:\n  etcd:\n    advertisedSubnets: [10.8.0.0/24]\n",
					),
				},
			)
			updated, err := original.WithProviderNetworks(
				providerCluster(v1alpha1.ProviderHetzner, ""),
			)
			require.NoError(t, err)

			controlPlane := updated.ControlPlane()
			assert.Equal(
				t,
				[]string{"10.9.0.0/24"},
				controlPlane.K8sNodeConfig().NodeIP().ValidSubnets(),
			)
			assert.Equal(
				t,
				[]string{"10.8.0.0/24"},
				controlPlane.EtcdMemberConfig().AdvertisedSubnets(),
			)
			assert.Equal(
				t,
				[]string{v1alpha1.DefaultHetznerNetworkCIDR},
				updated.Worker().K8sNodeConfig().NodeIP().ValidSubnets(),
				"a role without its own selection still gets the private network",
			)
		})
	}
}

func TestConfigs_WithProviderNetworksRejectsInvalidHetznerNetwork(t *testing.T) {
	t.Parallel()

	_, err := providerNetworkConfigs(t, talosconfig.TalosVersion1_12).WithProviderNetworks(
		providerCluster(v1alpha1.ProviderHetzner, "not-a-cidr"),
	)

	require.ErrorContains(t, err, "invalid private node network CIDR")
}

func TestConfigs_WithProviderNetworksLeavesOtherProvidersUnchanged(t *testing.T) {
	t.Parallel()

	for _, provider := range []v1alpha1.Provider{
		v1alpha1.ProviderDocker, v1alpha1.ProviderOmni, "",
	} {
		original := providerNetworkConfigs(t, talosconfig.TalosVersion1_12)
		updated, err := original.WithProviderNetworks(providerCluster(provider, ""))
		require.NoError(t, err)
		assert.Same(t, original, updated)
	}
}

// The private network is IPv4 only. Pinning it must not cost a dual-stack node
// its IPv6 address, change which family is primary, nor give an IPv6-only cluster
// an IPv4 one.
func TestConfigs_WithProviderNetworksKeepsHetznerAddressFamilies(t *testing.T) {
	t.Parallel()

	for services, want := range map[string][]string{
		"[10.96.0.0/12, 'fd00:96::/112']": {v1alpha1.DefaultHetznerNetworkCIDR, "::/0"},
		"['fd00:96::/112', 10.96.0.0/12]": {"::/0", v1alpha1.DefaultHetznerNetworkCIDR},
		"['fd00:96::/112']":               {"::/0"},
	} {
		for _, contract := range providerNetworkContracts() {
			t.Run(contract.String()+"/"+services, func(t *testing.T) {
				t.Parallel()

				content := "cluster:\n  network:\n    serviceSubnets: " + services + "\n"
				if contract.MultidocKubernetesConfigSupported() {
					content = "apiVersion: v1alpha1\nkind: KubeNetworkConfig\nserviceSubnets: " + services + "\n"
				}

				original := providerNetworkConfigs(t, contract, talos.Patch{
					Path:    "cluster",
					Scope:   talos.PatchScopeCluster,
					Content: []byte(content),
				})
				updated, err := original.WithProviderNetworks(
					providerCluster(v1alpha1.ProviderHetzner, ""),
				)
				require.NoError(t, err)

				for _, node := range []talosconfig.Provider{updated.ControlPlane(), updated.Worker()} {
					assert.Equal(t, want, node.K8sNodeConfig().NodeIP().ValidSubnets())
				}
			})
		}
	}
}

func flannelPatch(contract *talosconfig.VersionContract, arg string) talos.Patch {
	content := "cluster:\n  network:\n    cni:\n      name: flannel\n      flannel:\n" +
		"        extraArgs: ['" + arg + "']\n"
	if contract.MultidocKubernetesConfigSupported() {
		content = "apiVersion: v1alpha1\nkind: KubeFlannelCNIConfig\nextraArgs: ['" + arg + "']\n"
	}

	return talos.Patch{
		Path: "flannel", Scope: talos.PatchScopeControlPlane, Content: []byte(content),
	}
}

// Flannel takes the default route's interface, which on Hetzner is the public
// one, where the firewalls drop its tunnel (ksail#8554).
func TestConfigs_WithProviderNetworksSelectsHetznerFlannelInterface(t *testing.T) {
	t.Parallel()

	for _, contract := range providerNetworkContracts() {
		for configured, want := range map[string]string{
			"":              "--iface-can-reach=10.0.0.1",
			"172.20.9.0/16": "--iface-can-reach=172.20.0.1",
		} {
			t.Run(contract.String()+"/"+want, func(t *testing.T) {
				t.Parallel()

				cluster := providerCluster(v1alpha1.ProviderHetzner, configured)
				original := providerNetworkConfigs(t, contract)
				updated, err := original.WithProviderNetworks(cluster)
				require.NoError(t, err)

				flannel := updated.ControlPlane().K8sFlannelCNIConfig()
				assert.Equal(t, []string{want}, flannel.ExtraArgs())

				before := original.ControlPlane().K8sFlannelCNIConfig()
				assert.Equal(t, before.BackendType(), flannel.BackendType())
				assert.Equal(t, before.BackendPort(), flannel.BackendPort())

				again, err := updated.WithProviderNetworks(cluster)
				require.NoError(t, err)
				assert.Same(t, updated, again)
			})
		}
	}
}

func TestConfigs_WithProviderNetworksKeepsPatchedFlannelInterface(t *testing.T) {
	t.Parallel()

	tests := map[string][]string{
		"--iface=eth9":          {"--iface=eth9"},
		"-public-ip=10.0.1.9":   {"-public-ip=10.0.1.9"},
		"--public-ipv6=fd00::9": {"--public-ipv6=fd00::9", "--iface-can-reach=10.0.0.1"},
	}

	for _, contract := range providerNetworkContracts() {
		for arg, want := range tests {
			t.Run(contract.String()+"/"+arg, func(t *testing.T) {
				t.Parallel()

				updated, err := providerNetworkConfigs(t, contract, flannelPatch(contract, arg)).
					WithProviderNetworks(providerCluster(v1alpha1.ProviderHetzner, ""))
				require.NoError(t, err)
				assert.Equal(t, want, updated.ControlPlane().K8sFlannelCNIConfig().ExtraArgs())
			})
		}
	}
}

func TestConfigs_WithProviderNetworksKeepsDisabledFlannel(t *testing.T) {
	t.Parallel()

	for _, contract := range providerNetworkContracts() {
		t.Run(contract.String(), func(t *testing.T) {
			t.Parallel()

			updated, err := providerNetworkConfigs(t, contract, talos.Patch{
				Path:    "cni",
				Scope:   talos.PatchScopeCluster,
				Content: []byte("cluster:\n  network:\n    cni:\n      name: none\n"),
			}).WithProviderNetworks(providerCluster(v1alpha1.ProviderHetzner, ""))
			require.NoError(t, err)
			assert.Nil(t, updated.ControlPlane().K8sFlannelCNIConfig())
		})
	}
}

// Flannel needs an IPv6 address on its interface for an IPv6 pod network, and
// the private network has none.
func TestConfigs_WithProviderNetworksKeepsFlannelDefaultForIPv6Pods(t *testing.T) {
	t.Parallel()

	for _, contract := range providerNetworkContracts() {
		t.Run(contract.String(), func(t *testing.T) {
			t.Parallel()

			const pods = "podSubnets: [10.244.0.0/16, 'fd00:244::/56']\n"

			content := "cluster:\n  network:\n    " + pods
			if contract.MultidocKubernetesConfigSupported() {
				content = "apiVersion: v1alpha1\nkind: KubeNetworkConfig\n" + pods
			}

			updated, err := providerNetworkConfigs(t, contract, talos.Patch{
				Path: "pods", Scope: talos.PatchScopeCluster, Content: []byte(content),
			}).WithProviderNetworks(providerCluster(v1alpha1.ProviderHetzner, ""))
			require.NoError(t, err)
			assert.Empty(t, updated.ControlPlane().K8sFlannelCNIConfig().ExtraArgs())
		})
	}
}
