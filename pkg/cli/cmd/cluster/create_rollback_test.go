package cluster_test

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/cli/cmd/cluster"
	dockerpkg "github.com/devantler-tech/ksail/v7/pkg/client/docker"
	"github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/network"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

var errCreateFailed = errors.New("port is already allocated")

const (
	rollbackCluster = "my-cluster"
	rollbackNetwork = "k3d-my-cluster"
)

// rollbackDocker is a Docker that remembers its registries and networks.
type rollbackDocker struct {
	containers []container.Summary
	networks   []network.Summary
}

// addRegistry adds a registry container labelled for the cluster.
func (d *rollbackDocker) addRegistry(name, clusterName string) {
	d.containers = append(d.containers, container.Summary{
		ID:    name + "-id",
		Names: []string{"/" + name},
		Image: dockerpkg.RegistryImageName,
		State: container.StateRunning,
		Labels: map[string]string{
			dockerpkg.RegistryLabelKey:        name,
			dockerpkg.RegistryClusterLabelKey: clusterName,
		},
	})
}

func (d *rollbackDocker) addNetwork(name string, labels map[string]string) {
	d.networks = append(d.networks, network.Summary{ID: name + "-id", Name: name, Labels: labels})
}

// left returns the names of everything that is still there.
func (d *rollbackDocker) left() []string {
	names := make([]string, 0, len(d.containers)+len(d.networks))
	for _, summary := range d.containers {
		names = append(names, summary.Names[0][1:])
	}

	for _, nw := range d.networks {
		names = append(names, nw.Name)
	}

	return names
}

func newRollbackDocker(t *testing.T) *rollbackDocker {
	t.Helper()
	setupMockRegistryBackend(t)

	docker := &rollbackDocker{}
	docker.addRegistry("other-docker.io", "other")

	client := dockerpkg.NewMockAPIClient(t)

	client.EXPECT().ContainerList(mock.Anything, mock.Anything).RunAndReturn(
		func(_ context.Context, options container.ListOptions) ([]container.Summary, error) {
			if len(options.Filters.Get("network")) > 0 {
				return nil, nil
			}

			return slices.Clone(docker.containers), nil
		}).Maybe()
	client.EXPECT().ContainerInspect(mock.Anything, mock.Anything).
		Return(container.InspectResponse{
			ContainerJSONBase: &container.ContainerJSONBase{},
			Config:            &container.Config{},
			NetworkSettings:   &container.NetworkSettings{},
		}, nil).Maybe()
	client.EXPECT().ContainerStop(mock.Anything, mock.Anything, mock.Anything).
		Return(nil).Maybe()
	client.EXPECT().ContainerRemove(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(
		func(_ context.Context, id string, _ container.RemoveOptions) error {
			docker.containers = slices.DeleteFunc(
				docker.containers,
				func(summary container.Summary) bool { return summary.ID == id },
			)

			return nil
		}).Maybe()
	docker.expectNetworks(client)
	client.EXPECT().Close().Return(nil).Maybe()
	client.EXPECT().Ping(mock.Anything).Return(types.Ping{}, nil).Maybe()

	t.Cleanup(cluster.SetDockerClientInvokerForTests(
		func(_ *cobra.Command, operation func(dockerpkg.Client) error) error {
			return operation(client)
		},
	))

	return docker
}

// expectNetworks lets the client list, create and remove networks.
func (d *rollbackDocker) expectNetworks(client *dockerpkg.MockAPIClient) {
	client.EXPECT().NetworkList(mock.Anything, mock.Anything).RunAndReturn(
		func(context.Context, network.ListOptions) ([]network.Summary, error) {
			return slices.Clone(d.networks), nil
		}).Maybe()
	client.EXPECT().NetworkCreate(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(
		func(
			_ context.Context, name string, options network.CreateOptions,
		) (network.CreateResponse, error) {
			d.addNetwork(name, options.Labels)

			return network.CreateResponse{ID: name + "-id"}, nil
		}).Maybe()
	client.EXPECT().NetworkConnect(mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		Return(nil).Maybe()
	client.EXPECT().NetworkRemove(mock.Anything, mock.Anything).RunAndReturn(
		func(_ context.Context, id string) error {
			d.networks = slices.DeleteFunc(
				d.networks,
				func(nw network.Summary) bool { return nw.ID == id },
			)

			return nil
		}).Maybe()
}

// failCreate runs a K3s create that adds a mirror registry and then fails, and returns its output.
func failCreate(
	t *testing.T, docker *rollbackDocker, existing map[string]struct{}, complete bool,
) string {
	t.Helper()

	t.Cleanup(cluster.ExportSetListDockerClusters(
		func(context.Context) (map[string]struct{}, bool) { return existing, complete },
	))
	t.Cleanup(cluster.SetProvisionerFactoryForTests(fakeFactory{onCreate: func() error {
		docker.addRegistry("my-cluster-docker.io", rollbackCluster)

		return errCreateFailed
	}}))
	useFakeIdentityMarker(t)

	cmd := cluster.NewCreateCmd()

	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetContext(t.Context())
	cmd.SetArgs([]string{"--distribution", "K3s", "--name", rollbackCluster})

	require.ErrorIs(t, cmd.Execute(), errCreateFailed, "the create's own error is what counts")

	return out.String()
}

// TestCreate_Failed_RemovesOnlyWhatItAdded reproduces #8360: a create that failed after its registry
// stage left its registries and network running.
//
//nolint:paralleltest // uses t.Chdir and mutates shared test hooks
func TestCreate_Failed_RemovesOnlyWhatItAdded(t *testing.T) {
	ownNetwork := map[string]string{"talos.owned": "true", "talos.cluster.name": rollbackNetwork}

	tests := map[string]struct {
		before   func(docker *rollbackDocker)
		existing map[string]struct{}
		unsure   bool
		left     []string
		output   []string
	}{
		"nothing before": {
			left:   []string{"other-docker.io"},
			output: []string{"was not created, so what this attempt added is removed"},
		},
		"registry and network existed": {
			before: func(docker *rollbackDocker) {
				docker.addRegistry("my-cluster-ghcr.io", rollbackCluster)
				docker.addNetwork(rollbackNetwork, ownNetwork)
			},
			left:   []string{"other-docker.io", "my-cluster-ghcr.io", rollbackNetwork},
			output: []string{"my-cluster-docker.io"},
		},
		"the cluster exists after all": {
			existing: map[string]struct{}{rollbackCluster: {}},
			left:     []string{"other-docker.io", "my-cluster-docker.io", rollbackNetwork},
			output: []string{
				"kept my-cluster-docker.io, " + rollbackNetwork,
				`ksail cluster delete --name "` + rollbackCluster + `" --provider Docker`,
			},
		},
		"Docker cannot list its clusters": {
			unsure: true,
			left:   []string{"other-docker.io", "my-cluster-docker.io", rollbackNetwork},
			output: []string{"kept what the failed create added"},
		},
	}

	for name, testCase := range tests {
		t.Run(name, func(t *testing.T) {
			t.Chdir(t.TempDir())

			docker := newRollbackDocker(t)
			if testCase.before != nil {
				testCase.before(docker)
			}

			output := failCreate(t, docker, testCase.existing, !testCase.unsure)
			for _, expected := range testCase.output {
				require.Contains(t, output, expected)
			}

			require.ElementsMatch(t, testCase.left, docker.left(), output)
		})
	}
}
