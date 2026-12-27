package talosprovisioner

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	talosconfigmanager "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/talos"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	"github.com/hetznercloud/hcloud-go/v2/hcloud"
	talosconfig "github.com/siderolabs/talos/pkg/machinery/config"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
)

// refusedRemovals returns every reason to refuse a removal that can be read before it starts.
func refusedRemovals() map[string]func(*testing.T, *removalFixture) {
	refusals := map[string]func(*testing.T, *removalFixture){
		"attached volume": func(_ *testing.T, fixture *removalFixture) {
			fixture.servers[1].Volumes = []*hcloud.Volume{{ID: 71}}
		},
		"persistent volume": func(_ *testing.T, fixture *removalFixture) {
			fixture.volumes = []corev1.PersistentVolume{
				removalLocalVolume("fixture-control-plane-1"),
			}
		},
		"second server's workload": func(_ *testing.T, fixture *removalFixture) {
			pod := removalApplicationPod()
			pod.Spec.NodeName = "fixture-control-plane-3"
			fixture.pods = []corev1.Pod{pod}
		},
		"no floating address": func(_ *testing.T, fixture *removalFixture) {
			fixture.noFloatingIP = true
		},
		"too few control planes": func(_ *testing.T, fixture *removalFixture) {
			delete(fixture.servers, 2)
		},
		"unfinished removal": func(t *testing.T, fixture *removalFixture) {
			t.Helper()

			record := filepath.Join(
				filepath.Dir(fixture.provisioner.options.KubeconfigPath),
				removalRecordName("fixture", 1),
			)
			require.NoError(t, os.WriteFile(record, []byte("{}"), removalRecordPermissions))
		},
	}

	for _, scenario := range []string{
		"unready survivor", "native provider mismatch", "PVC on target",
		"Longhorn target", "API unhealthy", "etcd unhealthy",
	} {
		refusals[scenario] = func(_ *testing.T, fixture *removalFixture) {
			configureUnprovenRemoval(fixture, scenario)
		}
	}

	return refusals
}

func removalSpecs() (*v1alpha1.ClusterSpec, *v1alpha1.ClusterSpec) {
	return &v1alpha1.ClusterSpec{ControlPlanes: 5}, &v1alpha1.ClusterSpec{ControlPlanes: 3}
}

func requireNothingChanged(t *testing.T, fixture *removalFixture) {
	t.Helper()

	fixture.mu.Lock()
	defer fixture.mu.Unlock()

	require.Empty(t, fixture.apiWrites)
	require.Empty(t, fixture.events, "no snapshot, leave or deletion")
	require.Empty(t, fixture.forfeits, "checking must not move etcd leadership")
}

// The first step refuses, so neither the firewall rules nor an allowed partition wipe, which
// cannot be undone, is applied before the refusal (#9148).
func TestARefusedRemovalStopsTheUpdateBeforeItsFirstChange(t *testing.T) {
	t.Parallel()

	for name, configure := range refusedRemovals() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			fixture := newRemovalFixture(t)
			fixture.provisioner.hetznerOpts = &v1alpha1.OptionsHetzner{
				FloatingIPEnabled: true, AllowedCIDRs: []string{"198.51.100.0/24"},
			}

			configure(t, fixture)

			oldSpec, newSpec := removalSpecs()
			result := clusterupdate.NewEmptyUpdateResult()
			result.InPlaceChanges = []clusterupdate.Change{{Field: "hetzner.allowedCidrs"}}
			result.WipeRequired = []clusterupdate.Change{
				{Field: "talos.systemDiskEncryption.ephemeral"},
			}

			first := fixture.provisioner.updateApplySteps(
				"fixture", oldSpec, newSpec, result, result,
				clusterupdate.UpdateOptions{Force: true},
			)[0]

			require.Error(t, first.run(t.Context()))
			requireNothingChanged(t, fixture)
		})
	}
}

// useRunningFloatingIPConfig lets every node run the configuration of its floating address, so
// the removal is the only planned change.
func useRunningFloatingIPConfig(t *testing.T, fixture *removalFixture) {
	t.Helper()

	configs, err := talosconfigmanager.NewDefaultConfigsWithPatches(nil)
	require.NoError(t, err)
	configs, err = configs.WithEndpoint(fixture.floatingAddress)
	require.NoError(t, err)
	configs, err = configs.WithCertSANs([]string{fixture.floatingAddress})
	require.NoError(t, err)
	configs, err = configs.WithHetznerVIP(fixture.floatingAddress, "fixture-token")
	require.NoError(t, err)

	fixture.provisioner.hetznerOpts = &v1alpha1.OptionsHetzner{ //nolint:gosec // env var name, not a credential
		FloatingIPEnabled: true,
		TokenEnvVar:       "KSAIL_TEST_UNSET_HCLOUD_TOKEN",
	}
	fixture.provisioner.nodeConfigFetcher = func(
		context.Context, string,
	) (talosconfig.Provider, error) {
		return configs.ControlPlane(), nil
	}
}

// The update command calls CheckUpdate before it upgrades any version.
func TestCheckUpdateRefusesAControlPlaneRemoval(t *testing.T) {
	t.Parallel()

	for name, test := range map[string]struct {
		configure func(*removalFixture)
		refusal   string
	}{
		"application on the target": {
			configure: func(fixture *removalFixture) {
				configureUnprovenRemoval(fixture, "PVC on target")
			},
			refusal: "application pods must be absent",
		},
		"removable": {configure: func(*removalFixture) {}},
		// The removal moves leadership itself, so this is no reason to refuse.
		"the target leads etcd": {
			configure: func(fixture *removalFixture) { fixture.leader = removalMemberID(1) },
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			fixture := newRemovalFixture(t)
			useRunningFloatingIPConfig(t, fixture)

			test.configure(fixture)

			oldSpec, newSpec := removalSpecs()
			err := fixture.provisioner.CheckUpdate(
				t.Context(), "fixture", oldSpec, newSpec,
				clusterupdate.UpdateOptions{Force: true},
			)

			if test.refusal == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, test.refusal)
			}

			requireNothingChanged(t, fixture)
		})
	}
}
