package talosprovisioner_test

import (
	"context"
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

// The update command calls CheckUpdate before it upgrades any version, so a refusal has to come
// from there and not only from Update.
//
//nolint:paralleltest // uses t.Setenv.
func TestCheckUpdateRefusesBeforeAnyChange(t *testing.T) {
	encrypted := sysctlPatch("machine:\n  systemDiskEncryption:\n    ephemeral:\n" +
		"      provider: luks2\n      keys:\n        - nodeID: {}\n          slot: 0\n")

	for name, test := range map[string]struct {
		patches []talosconfigmanager.Patch
		worker  string
		opts    clusterupdate.UpdateOptions
		refusal error
	}{
		"nothing to refuse": {worker: "cx22"},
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
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(v1alpha1.DefaultHetznerTokenEnvVar, "")

			configs, err := talosconfigmanager.NewDefaultConfigsWithPatches(test.patches)
			require.NoError(t, err)

			calls := &fipUpdateCalls{}
			server := fipUpdateTestServerWithServers(
				t, false, calls, fipUpdateControlPlaneServerJSON, fipUpdateWorkerServerJSON,
			)
			running := runningWithHostname(t, talosprovisioner.RoleControlPlane, "fip-cluster-cp-0")
			provisioner := talosprovisioner.NewProvisioner(configs, nil).
				WithHetznerOptions(v1alpha1.OptionsHetzner{
					ControlPlaneServerType: "cx22", WorkerServerType: test.worker,
				}).
				WithInfraProvider(newFipUpdateProvider(server.URL)).
				WithNodeConfigFetcherForTest(
					func(context.Context, string) (talosconfig.Provider, error) {
						return running, nil
					},
				).
				WithLogWriter(io.Discard)
			withUnreachableEndpointProbe(provisioner)

			spec := &v1alpha1.ClusterSpec{ControlPlanes: 1, Workers: 1}

			err = provisioner.CheckUpdate(t.Context(), "fip-cluster", spec, spec, test.opts)
			require.ErrorIs(t, err, test.refusal)
			assert.Zero(t, calls.create.Load()+calls.assign.Load()+calls.del.Load())
		})
	}
}
