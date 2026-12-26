package cluster_test

import (
	"context"
	"errors"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/cli/cmd/cluster"
	dockerpkg "github.com/devantler-tech/ksail/v7/pkg/client/docker"
	clusterprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster"
	"github.com/docker/docker/api/types/container"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

var (
	errDisconnectFailed = errors.New("disconnect failed")
	errStopAfterDelete  = errors.New("stop after delete")
)

type provisionerFactory struct {
	provisioner clusterprovisioner.Provisioner
}

func (f provisionerFactory) Create(
	context.Context, *v1alpha1.Cluster,
) (clusterprovisioner.Provisioner, any, error) {
	return f.provisioner, nil, nil
}

// The create half refuses an old registry that is still connected. Discovery can miss it, for
// example after a newer registry image was pulled, so it is disconnected by its name before the
// cluster is deleted.
//
//nolint:paralleltest // overrides the process-global provisioner factory and Docker invoker.
func TestRecreateDisconnectsAnUndiscoveredLocalRegistryBeforeTheDelete(t *testing.T) {
	for name, test := range map[string]struct {
		disconnectErr error
		wantErr       error
		wantSteps     []string
	}{
		"disconnected": {
			wantErr: errStopAfterDelete, wantSteps: []string{"disconnect", "delete"},
		},
		"disconnect fails": {
			disconnectErr: errDisconnectFailed,
			wantErr:       errDisconnectFailed,
			wantSteps:     []string{"disconnect"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			var steps []string

			provisioner := clusterprovisioner.NewMockProvisioner(t)
			provisioner.EXPECT().Delete(mock.Anything, "local").
				RunAndReturn(func(context.Context, string) error {
					steps = append(steps, "delete")

					return errStopAfterDelete
				}).Maybe()
			t.Cleanup(cluster.SetProvisionerFactoryForTests(provisionerFactory{provisioner}))

			client := dockerWithUndiscoveredRegistry(t)
			client.EXPECT().
				NetworkDisconnect(mock.Anything, "kind", "old", true).
				RunAndReturn(func(context.Context, string, string, bool) error {
					steps = append(steps, "disconnect")

					return test.disconnectErr
				}).Once()
			t.Cleanup(cluster.SetDockerClientInvokerForTests(
				func(_ *cobra.Command, operation func(dockerpkg.Client) error) error {
					return operation(client)
				},
			))

			ctx := localTalosContext()
			ctx.ClusterCfg.Spec.Cluster.Distribution = v1alpha1.DistributionVanilla

			err := cluster.ExportExecuteRecreateFlow(dockerHostTestCommand(t), ctx, "local")

			require.ErrorIs(t, err, test.wantErr)
			assert.Equal(t, test.wantSteps, steps)
		})
	}
}

// dockerWithUndiscoveredRegistry lists the local registry by its label only, not by its image.
func dockerWithUndiscoveredRegistry(t *testing.T) *dockerpkg.MockAPIClient {
	t.Helper()

	client := dockerpkg.NewMockAPIClient(t)
	client.EXPECT().
		ContainerList(mock.Anything, mock.Anything).
		RunAndReturn(func(
			_ context.Context, options container.ListOptions,
		) ([]container.Summary, error) {
			label := dockerpkg.RegistryLabelKey + "=local-local-registry"
			if options.Filters.ExactMatch("label", label) && options.Filters.Contains("label") {
				return []container.Summary{{ID: "old"}}, nil
			}

			return nil, nil
		})
	client.EXPECT().
		ContainerInspect(mock.Anything, "old").
		Return(container.InspectResponse{}, nil).
		Maybe()

	return client
}
