package mirrorregistry

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	dockerhelpers "github.com/devantler-tech/ksail/v7/pkg/cli/dockerutil"
	"github.com/devantler-tech/ksail/v7/pkg/cli/flags"
	"github.com/devantler-tech/ksail/v7/pkg/cli/setup/localregistry"
	dockerclient "github.com/devantler-tech/ksail/v7/pkg/client/docker"
	"github.com/devantler-tech/ksail/v7/pkg/notify"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/registry"
	"github.com/devantler-tech/ksail/v7/pkg/timer"
	"github.com/spf13/cobra"
)

// ErrNoRegistriesFound is returned when no registries are found on the network.
var ErrNoRegistriesFound = errors.New("no registries found on network")

// ErrRegistriesNotDeleted is returned when Docker did not remove every registry it was asked to.
var ErrRegistriesNotDeleted = errors.New("docker did not remove")

// CleanupDependencies holds dependencies for mirror registry cleanup operations.
type CleanupDependencies struct {
	DockerInvoker     func(*cobra.Command, func(dockerclient.Client) error) error
	LocalRegistryDeps localregistry.Dependencies
}

// DefaultCleanupDependencies returns the default cleanup dependencies.
func DefaultCleanupDependencies() CleanupDependencies {
	return CleanupDependencies{
		DockerInvoker:     dockerhelpers.WithDockerClient,
		LocalRegistryDeps: localregistry.DefaultDependencies(),
	}
}

// CleanupPreDiscoveredRegistries deletes registries that were discovered before cluster deletion.
// This is the exported version for use by the simplified delete command. It returns
// ErrRegistriesNotDeleted, with their names, when some of them are still there.
func CleanupPreDiscoveredRegistries(
	cmd *cobra.Command,
	tmr timer.Timer,
	registries []dockerclient.RegistryInfo,
	deleteVolumes bool,
	cleanupDeps CleanupDependencies,
) error {
	if len(registries) == 0 {
		return ErrNoRegistriesFound
	}

	deletedNames, err := deleteRegistriesByInfoCore(cmd, registries, deleteVolumes, cleanupDeps)
	if err != nil {
		return err
	}

	displayRegistryCleanupOutputWithTimer(cmd, tmr, deletedNames)

	remaining := slices.DeleteFunc(Names(registries), func(name string) bool {
		return slices.Contains(deletedNames, name)
	})
	if len(remaining) > 0 {
		return fmt.Errorf("%w: %s", ErrRegistriesNotDeleted, strings.Join(remaining, ", "))
	}

	return nil
}

// Names returns the container names of the registries.
func Names(registries []dockerclient.RegistryInfo) []string {
	names := make([]string, 0, len(registries))
	for _, reg := range registries {
		names = append(names, reg.Name)
	}

	return names
}

// CleanupRegistriesByNetwork discovers and cleans up all registry containers by network.
// This is the exported version for use by the simplified delete command.
// Only registries belonging to the specified cluster (by name prefix) are deleted.
func CleanupRegistriesByNetwork(
	cmd *cobra.Command,
	tmr timer.Timer,
	distribution v1alpha1.Distribution,
	clusterName string,
	deleteVolumes bool,
	otherClusters []string,
	cleanupDeps CleanupDependencies,
) error {
	networkName := GetNetworkNameForDistribution(distribution, clusterName)

	registryNames, found, err := deleteRegistriesOnNetworkCore(
		cmd,
		networkName,
		clusterName,
		deleteVolumes,
		otherClusters,
		cleanupDeps,
	)
	if err != nil {
		return err
	}

	if !found {
		return ErrNoRegistriesFound
	}

	displayRegistryCleanupOutputWithTimer(cmd, tmr, registryNames)

	return nil
}

// CleanupK3dNetwork removes the Docker network KSail created for a deleted K3s cluster.
//
// KSail creates that network before k3d runs, so that the mirror registries can join it. k3d then
// treats it as an external network and leaves it behind on delete (#9083). Call this after the
// registry cleanup, because a network that containers still use is kept. The other distributions
// need no such step: Kind clusters share one network, and Talos and vCluster remove their own.
func CleanupK3dNetwork(
	cmd *cobra.Command,
	clusterName string,
	cleanupDeps CleanupDependencies,
) error {
	networkName := GetNetworkNameForDistribution(v1alpha1.DistributionK3s, clusterName)

	return CleanupNetwork(cmd, networkName, cleanupDeps)
}

// CleanupNetwork removes the Docker network if KSail created it and no container uses it.
func CleanupNetwork(
	cmd *cobra.Command,
	networkName string,
	cleanupDeps CleanupDependencies,
) error {
	return cleanupDeps.DockerInvoker(cmd, func(dockerClient dockerclient.Client) error {
		err := registry.RemoveOwnedNetwork(
			cmd.Context(), dockerClient, networkName, cmd.OutOrStdout(),
		)
		if err != nil {
			return fmt.Errorf("clean up network: %w", err)
		}

		return nil
	})
}

// GetNetworkNameForDistribution returns the Docker network name for a given distribution.
func GetNetworkNameForDistribution(distribution v1alpha1.Distribution, clusterName string) string {
	switch distribution {
	case v1alpha1.DistributionVanilla:
		return "kind"
	case v1alpha1.DistributionK3s:
		return "k3d-" + clusterName
	case v1alpha1.DistributionTalos:
		return clusterName
	case v1alpha1.DistributionVCluster:
		return "vcluster." + clusterName
	case v1alpha1.DistributionKWOK:
		return "kwok-" + clusterName
	case v1alpha1.DistributionEKS, v1alpha1.DistributionGKE, v1alpha1.DistributionAKS:
		// The managed cloud distributions do not use a local Docker network.
		return ""
	default:
		return clusterName
	}
}

// deleteRegistriesByInfoCore performs the core deletion of registries by their info.
// Returns the list of deleted registry names.
func deleteRegistriesByInfoCore(
	cmd *cobra.Command,
	registries []dockerclient.RegistryInfo,
	deleteVolumes bool,
	cleanupDeps CleanupDependencies,
) ([]string, error) {
	var deletedNames []string

	err := cleanupDeps.DockerInvoker(cmd, func(dockerClient dockerclient.Client) error {
		registryMgr, mgrErr := dockerclient.NewRegistryManager(dockerClient)
		if mgrErr != nil {
			return fmt.Errorf("failed to create registry manager: %w", mgrErr)
		}

		reportKeptVolume(cmd, registries, deleteVolumes)

		names, deleteErr := registryMgr.DeleteRegistriesByInfo(
			cmd.Context(),
			registries,
			deleteVolumes,
		)

		deletedNames = names

		return reportStorageThatStayed(cmd, deleteErr)
	})

	return deletedNames, err
}

// deleteRegistriesOnNetworkCore performs the core deletion of registries on a network.
// Returns the list of deleted registry names and true if registries were found.
// Only registries belonging to the specified cluster (by name prefix) are deleted.
func deleteRegistriesOnNetworkCore(
	cmd *cobra.Command,
	networkName string,
	clusterName string,
	deleteVolumes bool,
	otherClusters []string,
	cleanupDeps CleanupDependencies,
) ([]string, bool, error) {
	var registryNames []string

	found := false

	err := cleanupDeps.DockerInvoker(cmd, func(dockerClient dockerclient.Client) error {
		registryMgr, mgrErr := dockerclient.NewRegistryManager(dockerClient)
		if mgrErr != nil {
			return fmt.Errorf("failed to create registry manager: %w", mgrErr)
		}

		// Discover registries connected to the network
		allRegistries, listErr := registryMgr.ListRegistriesOnNetwork(cmd.Context(), networkName)
		if listErr != nil {
			return fmt.Errorf("failed to list registries on network: %w", listErr)
		}

		// Filter to only include registries belonging to this cluster
		registries := filterRegistriesByClusterName(allRegistries, clusterName, otherClusters)

		if len(registries) == 0 {
			return nil
		}

		found = true

		// Extract names for notification
		for _, reg := range registries {
			registryNames = append(registryNames, reg.Name)
		}

		reportKeptVolume(cmd, registries, deleteVolumes)

		// Delete filtered registries by their info
		_, deleteErr := registryMgr.DeleteRegistriesByInfo(
			cmd.Context(),
			registries,
			deleteVolumes,
		)

		return reportStorageThatStayed(cmd, deleteErr)
	})

	return registryNames, found, err
}

// reportKeptVolume tells the user when the storage of a registry stays, although they asked to delete
// storage: a cluster of an earlier version keeps its images in a volume that all projects shared.
func reportKeptVolume(
	cmd *cobra.Command,
	registries []dockerclient.RegistryInfo,
	deleteVolumes bool,
) {
	if !deleteVolumes || !slices.ContainsFunc(registries, func(reg dockerclient.RegistryInfo) bool {
		return reg.VolumeName == dockerclient.SharedRegistryVolumeName
	}) {
		return
	}

	notify.WriteMessage(notify.Message{
		Type: notify.InfoType,
		Content: "keeping the Docker volume '%s': an earlier KSail version stored the images of all " +
			"your projects in it. When no cluster uses it and you need none of them, remove it " +
			"with 'docker volume rm %s'",
		Args:   []any{dockerclient.SharedRegistryVolumeName, dockerclient.SharedRegistryVolumeName},
		Writer: cmd.OutOrStdout(),
	})
}

// reportStorageThatStayed names every volume that Docker did not remove, so that the user can do it:
// its registry is gone, so another delete does not find it. Any other error is returned.
func reportStorageThatStayed(cmd *cobra.Command, deleteErr error) error {
	if deleteErr == nil {
		return nil
	}

	kept, ok := errors.AsType[*dockerclient.KeptVolumesError](deleteErr)
	if !ok {
		return fmt.Errorf("failed to delete registries: %w", deleteErr)
	}

	for _, volume := range kept.Volumes {
		message := notify.Message{Type: notify.WarningType, Writer: cmd.ErrOrStderr()}

		switch {
		case volume.Volume == "":
			message.Content = "Docker did not say which volume the registry '%s' used, so its images may " +
				"still be on this machine. List the volumes with 'docker volume ls': %v"
			message.Args = []any{volume.Registry, volume.Err}
		case volume.InUse():
			message.Content = "keeping the Docker volume '%s' of the registry '%s', because another " +
				"container uses it. When you need it no longer, remove it with 'docker volume rm %s'"
			message.Args = []any{volume.Volume, volume.Registry, volume.Volume}
		default:
			message.Content = "the Docker volume '%s' of the registry '%s' could not be removed. " +
				"Remove it with 'docker volume rm %s': %v"
			message.Args = []any{volume.Volume, volume.Registry, volume.Volume, volume.Err}
		}

		notify.WriteMessage(message)
	}

	return nil
}

// displayRegistryCleanupOutputWithTimer shows the cleanup stage output for deleted registries.
// This version uses timer.Timer directly instead of lifecycle.Deps.
func displayRegistryCleanupOutputWithTimer(
	cmd *cobra.Command,
	tmr timer.Timer,
	deletedNames []string,
) {
	if len(deletedNames) == 0 {
		return
	}

	if tmr != nil {
		tmr.NewStage()
	}

	notify.WriteMessage(notify.Message{
		Type:    notify.TitleType,
		Content: "Delete registries...",
		Emoji:   "🗑️",
		Writer:  cmd.OutOrStdout(),
	})

	for _, name := range deletedNames {
		notify.WriteMessage(notify.Message{
			Type:    notify.ActivityType,
			Content: "deleting '%s'",
			Writer:  cmd.OutOrStdout(),
			Args:    []any{name},
		})
	}

	outputTimer := flags.MaybeTimer(cmd, tmr)

	notify.WriteMessage(notify.Message{
		Type:    notify.SuccessType,
		Content: "registries deleted",
		Timer:   outputTimer,
		Writer:  cmd.OutOrStdout(),
	})
}
