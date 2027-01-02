package talosprovisioner_test

import (
	"io"
	"io/fs"
	"path/filepath"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	talosprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/talos"
	"github.com/stretchr/testify/require"
)

func TestUpdateApplyStep_RoutesMachineConfigForRollingReboot(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		rebootRequired bool
		wantInPlaceErr error
		wantRebootErr  error
	}{
		{
			name:           "mixed changes go through rolling reboot",
			rebootRequired: true,
			wantRebootErr:  fs.ErrNotExist,
		},
		{
			name:           "in-place only changes use in-place apply with rolling reboot enabled",
			wantInPlaceErr: talosprovisioner.ErrDockerNotAvailable,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			const clusterName = "reboot-test"

			// With loaded Talos configs, the in-place path tries to list nodes and
			// fails because no provider is configured. The rolling path fails earlier
			// while resolving the missing kubeconfig directory, before listing nodes.
			options := talosprovisioner.NewOptions().WithKubeconfigPath(
				filepath.Join(t.TempDir(), "missing", "kubeconfig"),
			)
			provisioner := talosprovisioner.NewProvisioner(
				createTestTalosConfigs(t, clusterName), options,
			).WithLogWriter(io.Discard)
			spec := &v1alpha1.ClusterSpec{ControlPlanes: 1}

			diff := inPlaceDiff()
			if test.rebootRequired {
				diff.RebootRequired = rebootRequiredDiff().RebootRequired
			}

			result := clusterupdate.NewUpdateResultFromDiff(diff)
			opts := clusterupdate.UpdateOptions{RollingReboot: true}
			inPlaceErr := provisioner.RunUpdateApplyStepWithOptionsForTest(
				t.Context(), "apply in-place config changes", clusterName,
				spec, spec, diff, result, opts,
			)
			require.ErrorIs(t, inPlaceErr, test.wantInPlaceErr)

			rebootErr := provisioner.RunUpdateApplyStepWithOptionsForTest(
				t.Context(), "apply reboot-required changes", clusterName,
				spec, spec, diff, result, opts,
			)
			require.ErrorIs(t, rebootErr, test.wantRebootErr)
		})
	}
}
