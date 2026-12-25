package talos_test

import (
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/talos"
	talosconfig "github.com/siderolabs/talos/pkg/machinery/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const legacyEtcdPatch = "cluster:\n  etcd:\n    advertisedSubnets: [10.8.0.0/24]\n" +
	"    listenSubnets: [10.8.0.0/24]\n    extraArgs:\n      election-timeout: \"5000\"\n"

// TestLegacyEtcdPatchReachesControlPlanesUnderEveryContract checks that the v1alpha1 etcd section
// users write keeps working when Talos 1.15 holds etcd in its own document.
func TestLegacyEtcdPatchReachesControlPlanesUnderEveryContract(t *testing.T) {
	t.Parallel()

	for _, contract := range []*talosconfig.VersionContract{
		talosconfig.TalosVersion1_12,
		talosconfig.TalosVersion1_14,
		talosconfig.TalosVersion1_15,
	} {
		for name, scope := range map[string]talos.PatchScope{
			"cluster":       talos.PatchScopeCluster,
			"control plane": talos.PatchScopeControlPlane,
		} {
			t.Run(contract.String()+"/"+name, func(t *testing.T) {
				t.Parallel()

				configs, err := talos.NewDefaultConfigsWithVersionContractAndPatches(
					"", contract, []talos.Patch{{
						Path: "etcd.yaml", Scope: scope, Content: []byte(legacyEtcdPatch),
					}},
				)
				require.NoError(t, err)

				// Regenerating from the stored patches migrates them again.
				configs, err = configs.WithName("renamed")
				require.NoError(t, err)

				member := configs.ControlPlane().EtcdMemberConfig()
				require.NotNil(t, member)
				assert.Equal(t, []string{"10.8.0.0/24"}, member.AdvertisedSubnets())
				assert.Equal(t, []string{"10.8.0.0/24"}, member.ListenSubnets())
				assert.Equal(t, []string{"5000"}, member.ExtraArgs()["election-timeout"])

				_, err = configs.ControlPlane().ValidateAsClient(containerMode{})
				require.NoError(t, err)

				// Before 1.15 Talos itself refuses the legacy section on workers.
				if scope == talos.PatchScopeControlPlane || contract.EtcdMultidocConfig() {
					_, err = configs.Worker().ValidateAsClient(containerMode{})
					require.NoError(t, err)
				}
			})
		}
	}
}

// TestLegacyEtcdPatchForWorkersIsDropped checks that a worker patch cannot put the control-plane
// document on a worker, which Talos refuses.
func TestLegacyEtcdPatchForWorkersIsDropped(t *testing.T) {
	t.Parallel()

	configs, err := talos.NewDefaultConfigsWithVersionContractAndPatches(
		"", talosconfig.TalosVersion1_15, []talos.Patch{{
			Path:  "worker.yaml",
			Scope: talos.PatchScopeWorker,
			Content: []byte(
				legacyEtcdPatch + "machine:\n  sysctls:\n    vm.max_map_count: \"262144\"\n",
			),
		}},
	)
	require.NoError(t, err)

	_, err = configs.Worker().ValidateAsClient(containerMode{})
	require.NoError(t, err)

	worker, err := configs.Worker().Bytes()
	require.NoError(t, err)
	assert.NotContains(t, string(worker), "EtcdMemberConfig")
	assert.Contains(t, string(worker), "vm.max_map_count")
}

// TestUnsupportedEtcdFieldNamesTheFieldOnly checks that a field with no 1.15 equivalent stops
// generation, and that the error never repeats the value, which can be a private key.
func TestUnsupportedEtcdFieldNamesTheFieldOnly(t *testing.T) {
	t.Parallel()

	_, err := talos.NewDefaultConfigsWithVersionContractAndPatches(
		"", talosconfig.TalosVersion1_15, []talos.Patch{{
			Path:    "etcd-ca.yaml",
			Scope:   talos.PatchScopeControlPlane,
			Content: []byte("cluster:\n  etcd:\n    ca:\n      key: do-not-print\n"),
		}},
	)
	require.ErrorIs(t, err, talos.ErrLegacyEtcdFieldUnsupported)
	assert.Contains(t, err.Error(), "cluster.etcd.ca")
	assert.Contains(t, err.Error(), "etcd-ca.yaml")
	assert.NotContains(t, err.Error(), "do-not-print")
}
