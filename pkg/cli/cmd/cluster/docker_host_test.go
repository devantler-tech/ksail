package cluster_test

import (
	"io"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/cli/cmd/cluster"
	"github.com/devantler-tech/ksail/v7/pkg/cli/lifecycle"
	"github.com/devantler-tech/ksail/v7/pkg/cli/setup/localregistry"
	dockerpkg "github.com/devantler-tech/ksail/v7/pkg/client/docker"
	ksailconfigmanager "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/ksail"
	talosconfigmanager "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/talos"
	talosprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/talos"
	"github.com/devantler-tech/ksail/v7/pkg/timer"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/docker/api/types/system"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func oldKernelInvoker(t *testing.T) func(*cobra.Command, func(dockerpkg.Client) error) error {
	t.Helper()

	return kernelInvoker(t, "6.8.0-117-generic")
}

// kernelInvoker runs Docker operations against a host that only answers what kernel it
// has. Any other request, such as creating a registry, fails the test.
func kernelInvoker(
	t *testing.T, kernel string,
) func(*cobra.Command, func(dockerpkg.Client) error) error {
	t.Helper()

	return func(_ *cobra.Command, operation func(dockerpkg.Client) error) error {
		client := dockerpkg.NewMockAPIClient(t)
		client.EXPECT().Info(mock.Anything).
			Return(system.Info{KernelVersion: kernel}, nil)

		return operation(client)
	}
}

func localTalosContext() *localregistry.Context {
	clusterCfg := &v1alpha1.Cluster{}
	clusterCfg.Spec.Cluster.Distribution = v1alpha1.DistributionTalos
	clusterCfg.Spec.Cluster.Provider = v1alpha1.ProviderDocker

	return &localregistry.Context{ClusterCfg: clusterCfg}
}

func dockerHostTestCommand(t *testing.T) *cobra.Command {
	t.Helper()

	cmd := &cobra.Command{Use: "test"}
	cmd.Flags().StringSlice("mirror-registry", []string{}, "")
	cmd.SetContext(t.Context())
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)

	return cmd
}

func TestCreateStopsBeforeRegistriesWhenTheKernelIsTooOldForTalos(t *testing.T) {
	t.Parallel()

	err := cluster.ExportEnsureLocalRegistriesReady(
		dockerHostTestCommand(t),
		localTalosContext(),
		lifecycle.Deps{Timer: timer.New()},
		&ksailconfigmanager.ConfigManager{Viper: viper.New()},
		localregistry.NewDependencies(localregistry.WithDockerInvoker(oldKernelInvoker(t))),
	)

	require.ErrorIs(t, err, talosprovisioner.ErrDockerHostKernelTooOld)
}

// A recreation deletes the cluster first, so the kernel must be checked before that.
//
//nolint:paralleltest // overrides the process-global provisioner factory and Docker invoker.
func TestRecreateKeepsTheClusterWhenTheKernelIsTooOldForTalos(t *testing.T) {
	factory := &countingFactory{}
	t.Cleanup(cluster.SetProvisionerFactoryForTests(factory))
	t.Cleanup(cluster.SetDockerClientInvokerForTests(oldKernelInvoker(t)))

	err := cluster.ExportExecuteRecreateFlow(dockerHostTestCommand(t), localTalosContext(), "local")

	require.ErrorIs(t, err, talosprovisioner.ErrDockerHostKernelTooOld)
	assert.Zero(t, factory.calls, "the existing cluster must not be deleted")
}

// Mirror registries, the Docker network and the nodes all read the range from the config, so it is
// settled before any of them is created.
func TestASecondTalosClusterGetsItsOwnNetworkRange(t *testing.T) {
	t.Parallel()

	configs, err := talosconfigmanager.NewDefaultConfigs()
	require.NoError(t, err)

	ctx := localTalosContext()
	ctx.TalosConfig = configs

	client := dockerpkg.NewMockAPIClient(t)
	client.EXPECT().Info(mock.Anything).Return(system.Info{KernelVersion: "6.15.0"}, nil)
	client.EXPECT().NetworkList(mock.Anything, mock.Anything).Return([]network.Summary{{
		Name: "first",
		IPAM: network.IPAM{
			Config: []network.IPAMConfig{{Subnet: talosconfigmanager.DefaultNetworkCIDR}},
		},
	}}, nil)

	err = cluster.ExportPrepareDockerHost(
		dockerHostTestCommand(t),
		ctx,
		localregistry.NewDependencies(localregistry.WithDockerInvoker(
			func(_ *cobra.Command, operation func(dockerpkg.Client) error) error {
				return operation(client)
			},
		)),
	)

	require.NoError(t, err)
	assert.Equal(t, "10.5.1.0/24", ctx.TalosConfig.NodeNetworkCIDR())
}
