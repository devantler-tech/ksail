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
					updated.ControlPlane().Cluster().Etcd().AdvertisedSubnets(),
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
				controlPlane.Cluster().Etcd().AdvertisedSubnets(),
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
