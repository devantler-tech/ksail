package talosprovisioner_test

import (
	"context"
	"errors"
	"io"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	talosconfigmanager "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/talos"
	clusterprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	talosprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/talos"
	talosconfig "github.com/siderolabs/talos/pkg/machinery/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var _ clusterprovisioner.UpdateChecker = (*talosprovisioner.Provisioner)(nil)

var errFixtureNodeUnread = errors.New("fixture node cannot be read")

// The update command calls CheckUpdate before it upgrades any version, so a refusal has to come
// from there and not only from Update.
func TestCheckUpdateRefusesBeforeAnyChange(t *testing.T) {
	encrypted := sysctlPatch("machine:\n  systemDiskEncryption:\n    ephemeral:\n" +
		"      provider: luks2\n      keys:\n        - nodeID: {}\n          slot: 0\n")

	for name, test := range map[string]struct {
		patches []talosconfigmanager.Patch
		worker  string
		opts    clusterupdate.UpdateOptions
		readErr error
		refusal error
		// releasesAddress disables a floating IP the cluster still has.
		releasesAddress bool
		// before is the old number of control planes; the new one is three.
		before int32
	}{
		"nothing to refuse": {worker: "cx22"},
		"a configuration that cannot be read": {
			patches: []talosconfigmanager.Patch{encrypted}, worker: "cx22",
			readErr: errFixtureNodeUnread, refusal: errFixtureNodeUnread,
		},
		"disk encryption": {
			patches: []talosconfigmanager.Patch{encrypted}, worker: "cx22",
			opts:    clusterupdate.UpdateOptions{AllowRollingRecreate: true},
			refusal: clusterupdate.ErrWipeRequired,
		},
		"disk encryption, allowed": {
			patches: []talosconfigmanager.Patch{encrypted}, worker: "cx22",
			opts: clusterupdate.UpdateOptions{Force: true},
		},
		"other workers": {
			worker: "cx32", refusal: clusterupdate.ErrRollingRecreateRequired,
		},
		"other workers, allowed": {
			worker: "cx32", opts: clusterupdate.UpdateOptions{AllowRollingRecreate: true},
		},
		"fewer control planes while the floating IP goes": {
			worker: "cx22", before: 5, releasesAddress: true,
			refusal: talosprovisioner.ErrFloatingIPChangeWithControlPlaneRemoval,
		},
		"the floating IP goes": {worker: "cx22", before: 3, releasesAddress: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(v1alpha1.DefaultHetznerTokenEnvVar, "")

			provisioner, calls := checkUpdateFixture(
				t, test.patches, test.worker, test.readErr, test.releasesAddress,
			)

			oldSpec := &v1alpha1.ClusterSpec{ControlPlanes: 1, Workers: 1}
			newSpec := oldSpec

			if test.before > 0 {
				oldSpec = &v1alpha1.ClusterSpec{ControlPlanes: test.before, Workers: 1}
				newSpec = &v1alpha1.ClusterSpec{ControlPlanes: 3, Workers: 1}
			}

			err := provisioner.CheckUpdate(
				t.Context(), "fip-cluster", oldSpec, newSpec, test.opts,
			)
			require.ErrorIs(t, err, test.refusal)
			assert.Zero(t, calls.create.Load()+calls.assign.Load()+calls.del.Load())
		})
	}
}

// checkUpdateFixture returns a cluster of one control plane and one cx22 worker.
func checkUpdateFixture(
	t *testing.T, patches []talosconfigmanager.Patch, worker string, readErr error,
	floatingIPPresent bool,
) (*talosprovisioner.Provisioner, *fipUpdateCalls) {
	t.Helper()

	configs, err := talosconfigmanager.NewDefaultConfigsWithPatches(patches)
	require.NoError(t, err)

	calls := &fipUpdateCalls{}
	server := fipUpdateTestServerWithServers(
		t, floatingIPPresent, calls, fipUpdateControlPlaneServerJSON, fipUpdateWorkerServerJSON,
	)
	running := runningWithHostname(t, talosprovisioner.RoleControlPlane, "fip-cluster-cp-0")
	provisioner := talosprovisioner.NewProvisioner(configs, nil).
		WithHetznerOptions(v1alpha1.OptionsHetzner{
			ControlPlaneServerType: "cx22", WorkerServerType: worker,
		}).
		WithInfraProvider(newFipUpdateProvider(server.URL)).
		WithNodeConfigFetcherForTest(
			func(context.Context, string) (talosconfig.Provider, error) {
				return running, readErr
			},
		).
		WithLogWriter(io.Discard)
	withUnreachableEndpointProbe(provisioner)

	return provisioner, calls
}
