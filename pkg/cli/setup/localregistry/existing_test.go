package localregistry_test

import (
	"context"
	"errors"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/cli/setup/localregistry"
	dockerclient "github.com/devantler-tech/ksail/v7/pkg/client/docker"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/registry"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/network"
	k3dv1alpha5 "github.com/k3d-io/k3d/v5/pkg/config/v1alpha5"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	kindv1alpha4 "sigs.k8s.io/kind/pkg/apis/config/v1alpha4"
)

var errDockerOff = errors.New("docker is off")

const local = "localhost:5050"

func registryContextFor(
	distribution v1alpha1.Distribution,
	provider v1alpha1.Provider,
	address string,
) *localregistry.Context {
	return &localregistry.Context{
		ClusterCfg: &v1alpha1.Cluster{Spec: v1alpha1.Spec{Cluster: v1alpha1.ClusterSpec{
			Distribution:  distribution,
			Provider:      provider,
			LocalRegistry: v1alpha1.LocalRegistry{Registry: address},
		}}},
		KindConfig: &kindv1alpha4.Cluster{Name: "shop"},
		K3dConfig:  &k3dv1alpha5.SimpleConfig{Name: "shop"},
	}
}

func depsWithContainers(
	t *testing.T,
	containers []container.Summary,
	err error,
) localregistry.Dependencies {
	t.Helper()

	client := dockerclient.NewMockAPIClient(t)
	client.EXPECT().ContainerList(mock.Anything, mock.Anything).Return(containers, err).Maybe()

	return localregistry.NewDependencies(localregistry.WithDockerInvoker(
		func(_ *cobra.Command, action func(dockerclient.Client) error) error {
			return action(client)
		},
	))
}

// attachedTo is a running registry container on the given network.
func attachedTo(name string) []container.Summary {
	return []container.Summary{{
		ID:    "registry",
		State: "running",
		NetworkSettings: &container.NetworkSettingsSummary{
			Networks: map[string]*network.EndpointSettings{name: {}},
		},
	}}
}

func TestMissing(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		distribution v1alpha1.Distribution
		provider     v1alpha1.Provider
		address      string
		containers   []container.Summary
		want         bool
	}{
		"no container": {
			v1alpha1.DistributionVanilla,
			v1alpha1.ProviderDocker,
			local,
			nil,
			true,
		},
		"no container for K3d": {
			v1alpha1.DistributionK3s,
			v1alpha1.ProviderDocker,
			local,
			nil,
			true,
		},
		"attached": {
			v1alpha1.DistributionK3s, v1alpha1.ProviderDocker, local, attachedTo("k3d-shop"), false,
		},
		// An update stopped before it attached the container.
		"only on another network": {
			v1alpha1.DistributionVanilla,
			v1alpha1.ProviderDocker,
			local,
			attachedTo("bridge"),
			true,
		},
		"not configured": {v1alpha1.DistributionVanilla, v1alpha1.ProviderDocker, "", nil, false},
		"external": {
			v1alpha1.DistributionVanilla, v1alpha1.ProviderDocker, "ghcr.io/acme/shop", nil, false,
		},
		"cluster inside another cluster": {
			v1alpha1.DistributionVanilla, v1alpha1.ProviderKubernetes, local, nil, false,
		},
		"provider left out on a cloud distribution": {
			v1alpha1.DistributionEKS, "", local, nil, false,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			missing, err := localregistry.Missing(
				newTestCmd(),
				registryContextFor(test.distribution, test.provider, test.address),
				depsWithContainers(t, test.containers, nil),
			)

			require.NoError(t, err)
			assert.Equal(t, test.want, missing)
		})
	}
}

// A registry that K3d created has no KSail labels, so creating it again would fail on its name.
func TestAddToExistingClusterRepairsTheRegistryOfK3d(t *testing.T) {
	t.Parallel()

	stopped := attachedTo("k3d-shop")
	stopped[0].State = "exited"

	tests := map[string]struct {
		containers []container.Summary
		repair     func(client *dockerclient.MockAPIClient)
	}{
		"stopped": {stopped, func(client *dockerclient.MockAPIClient) {
			client.EXPECT().
				ContainerStart(mock.Anything, "registry", mock.Anything).
				Return(nil).
				Once()
		}},
		"on another network": {attachedTo("bridge"), func(client *dockerclient.MockAPIClient) {
			client.EXPECT().
				NetworkConnect(mock.Anything, "k3d-shop", "registry", mock.Anything).
				Return(nil).
				Once()
		}},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			client := dockerclient.NewMockAPIClient(t)
			client.EXPECT().
				ContainerList(mock.Anything, mock.Anything).
				Return(test.containers, nil).
				Twice()
			test.repair(client)

			deps := localregistry.NewDependencies(localregistry.WithDockerInvoker(
				func(_ *cobra.Command, action func(dockerclient.Client) error) error {
					return action(client)
				},
			))
			deps.ServiceFactory = func(registry.Config) (registry.Service, error) {
				t.Error("the container exists, so nothing is created")

				return &attachedService{}, nil
			}

			cluster := registryContextFor(v1alpha1.DistributionK3s, v1alpha1.ProviderDocker, local)

			missing, err := localregistry.Missing(newTestCmd(), cluster, deps)
			require.NoError(t, err)
			assert.True(t, missing)

			err = localregistry.AddToExistingCluster(
				newTestCmd(), cluster, stubLifecycleDeps(), deps,
			)
			require.NoError(t, err)
		})
	}
}

func TestMissingReportsAFailedCheck(t *testing.T) {
	t.Parallel()

	missing, err := localregistry.Missing(
		newTestCmd(),
		registryContextFor(v1alpha1.DistributionVanilla, v1alpha1.ProviderDocker, local),
		depsWithContainers(t, nil, errDockerOff),
	)

	require.ErrorIs(t, err, errDockerOff)
	assert.False(t, missing)
}

type attachedService struct {
	registry.Service

	created  registry.CreateOptions
	networks []string
}

func (s *attachedService) Create(
	_ context.Context,
	opts registry.CreateOptions,
) (v1alpha1.OCIRegistry, error) {
	s.created = opts

	return v1alpha1.OCIRegistry{}, nil
}

func (s *attachedService) Start(
	_ context.Context,
	opts registry.StartOptions,
) (v1alpha1.OCIRegistry, error) {
	s.networks = append(s.networks, opts.NetworkName)

	return v1alpha1.OCIRegistry{}, nil
}

func TestAddToExistingClusterCreatesAndAttachesTheRegistry(t *testing.T) {
	t.Parallel()

	tests := map[v1alpha1.Distribution]string{
		v1alpha1.DistributionVanilla: "kind",
		v1alpha1.DistributionK3s:     "k3d-shop",
	}

	for distribution, networkName := range tests {
		t.Run(string(distribution), func(t *testing.T) {
			t.Parallel()

			service := &attachedService{}
			deps := depsWithContainers(t, nil, nil)
			deps.ServiceFactory = func(registry.Config) (registry.Service, error) {
				return service, nil
			}

			err := localregistry.AddToExistingCluster(
				newTestCmd(),
				registryContextFor(distribution, v1alpha1.ProviderDocker, local),
				stubLifecycleDeps(),
				deps,
			)

			require.NoError(t, err)
			assert.Equal(t, "shop-local-registry", service.created.Name)
			assert.Equal(t, 5050, service.created.Port)
			assert.Equal(t, networkName, service.networks[len(service.networks)-1])
		})
	}
}
