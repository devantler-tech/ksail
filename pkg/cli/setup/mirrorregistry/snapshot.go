package mirrorregistry

import (
	"fmt"
	"slices"

	v1alpha1 "github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	dockerclient "github.com/devantler-tech/ksail/v7/pkg/client/docker"
	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/api/types/network"
	"github.com/spf13/cobra"
)

// ClusterResources is what Docker holds for one cluster besides its nodes.
type ClusterResources struct {
	// Registries are the registry containers KSail labelled for the cluster.
	Registries []dockerclient.RegistryInfo
	// Network is the cluster's own network, or empty when there is none. The "kind" network is
	// never listed, because all Kind clusters share it.
	Network string
}

// IsEmpty reports whether there is nothing at all.
func (r ClusterResources) IsEmpty() bool {
	return len(r.Registries) == 0 && r.Network == ""
}

// Names returns the names of the registries and of the network.
func (r ClusterResources) Names() []string {
	names := Names(r.Registries)
	if r.Network != "" {
		names = append(names, r.Network)
	}

	return names
}

// AddedSince returns what is there now and was not there before. Registries are compared by
// container ID, so one that was replaced under the same name counts as added.
func (r ClusterResources) AddedSince(before ClusterResources) ClusterResources {
	var added ClusterResources

	for _, reg := range r.Registries {
		existed := slices.ContainsFunc(before.Registries, func(old dockerclient.RegistryInfo) bool {
			return old.ID == reg.ID
		})
		if !existed {
			added.Registries = append(added.Registries, reg)
		}
	}

	if before.Network == "" {
		added.Network = r.Network
	}

	return added
}

// ListClusterResources returns the registries and the network Docker holds for the cluster.
func ListClusterResources(
	cmd *cobra.Command,
	distribution v1alpha1.Distribution,
	clusterName string,
	cleanupDeps CleanupDependencies,
) (ClusterResources, error) {
	var resources ClusterResources

	err := cleanupDeps.DockerInvoker(cmd, func(dockerClient dockerclient.Client) error {
		registryMgr, err := dockerclient.NewRegistryManager(dockerClient)
		if err != nil {
			return fmt.Errorf("create registry manager: %w", err)
		}

		resources.Registries, err = registryMgr.ListRegistriesOfCluster(cmd.Context(), clusterName)
		if err != nil {
			return fmt.Errorf("list registries of cluster: %w", err)
		}

		networkName := GetNetworkNameForDistribution(distribution, clusterName)
		if distribution == v1alpha1.DistributionVanilla || networkName == "" {
			return nil
		}

		// Docker's name filter also matches parts of a name.
		networks, err := dockerClient.NetworkList(cmd.Context(), network.ListOptions{
			Filters: filters.NewArgs(filters.Arg("name", networkName)),
		})
		if err != nil {
			return fmt.Errorf("list networks: %w", err)
		}

		for _, candidate := range networks {
			if candidate.Name == networkName {
				resources.Network = networkName
			}
		}

		return nil
	})

	return resources, err
}
