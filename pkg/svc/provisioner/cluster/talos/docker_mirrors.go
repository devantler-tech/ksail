package talosprovisioner

import (
	"context"
	"fmt"
	"maps"
	"slices"

	talosconfigmanager "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/talos"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/registry"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	talosconfig "github.com/siderolabs/talos/pkg/machinery/config"
)

// useClusterMirrors gives the configs for new nodes the registry mirrors of the cluster.
func (p *Provisioner) useClusterMirrors(
	ctx context.Context,
	clusterName string,
	running talosconfig.Provider,
	configs *talosconfigmanager.Configs,
) error {
	mirrors, err := p.clusterMirrors(ctx, clusterName, running)
	if err != nil {
		return err
	}

	err = configs.ApplyMirrorRegistries(mirrors)
	if err != nil {
		return fmt.Errorf("apply the registry mirrors: %w", err)
	}

	return nil
}

// clusterMirrors returns the mirrors that new nodes reach through the registry containers KSail
// created for the cluster. The project files do not have those container names. A running node can
// have the wrong ones, when an older KSail added it, so the containers decide. Every other
// registry setting comes from the project files, because it can differ between control planes and
// workers. The containers have the logins themselves. Only Docker clusters have them.
func (p *Provisioner) clusterMirrors(
	ctx context.Context,
	clusterName string,
	running talosconfig.Provider,
) ([]talosconfigmanager.MirrorRegistry, error) {
	if !p.isDockerProvider() {
		return nil, nil
	}

	runningEndpoints := mirrorEndpoints(running)
	projectEndpoints := mirrorEndpoints(p.talosConfigs.ControlPlane())
	maps.Copy(projectEndpoints, mirrorEndpoints(p.talosConfigs.Worker()))

	// The project files win: they can replace a mirror of KSail with another address.
	configured := maps.Clone(runningEndpoints)
	maps.Copy(configured, projectEndpoints)

	if len(configured) == 0 {
		return nil, nil
	}

	containers, err := p.containerNames(ctx, clusterName)
	if err != nil {
		return nil, err
	}

	mirrors := make([]talosconfigmanager.MirrorRegistry, 0, len(configured))

	for _, host := range slices.Sorted(maps.Keys(configured)) {
		spec := []registry.MirrorSpec{{Host: host}}
		mirror := registry.BuildTalosMirrorRegistries(spec, clusterName)[0]
		unnamed := registry.BuildTalosMirrorRegistries(spec, "")[0]

		if !slices.Equal(configured[host], mirror.Endpoints) &&
			!slices.Equal(configured[host], unnamed.Endpoints) {
			continue
		}

		_, inProject := projectEndpoints[host]

		switch {
		case slices.Contains(containers, "/"+registry.BuildRegistryName(clusterName, host)):
			mirrors = append(mirrors, mirror)
		case inProject:
			p.logf(
				"  ⚠ The registry mirror for %s has no container in this cluster, so new nodes "+
					"cannot use it. Recreate the cluster to add the mirror\n",
				host,
			)
		}
	}

	return mirrors, nil
}

// mirrorEndpoints returns the addresses of each registry mirror in a node's config.
func mirrorEndpoints(config talosconfig.Provider) map[string][]string {
	endpoints := map[string][]string{}

	if config == nil || config.RawV1Alpha1() == nil ||
		config.RawV1Alpha1().MachineConfig == nil {
		return endpoints
	}

	//nolint:staticcheck // MachineRegistries is deprecated but still functional in Talos v1.x
	for host, mirror := range config.RawV1Alpha1().MachineConfig.MachineRegistries.RegistryMirrors {
		if mirror != nil {
			endpoints[host] = mirror.MirrorEndpoints
		}
	}

	return endpoints
}

// containerNames returns the names of the containers that start with the name of the cluster, the
// way Docker writes them, with a leading slash.
func (p *Provisioner) containerNames(ctx context.Context, clusterName string) ([]string, error) {
	containers, err := p.dockerClient.ContainerList(ctx, container.ListOptions{
		All:     true,
		Filters: filters.NewArgs(filters.Arg("name", "^/"+clusterName+"-")),
	})
	if err != nil {
		return nil, fmt.Errorf("list the registry containers: %w", err)
	}

	names := make([]string, 0, len(containers))
	for _, ctr := range containers {
		names = append(names, ctr.Names...)
	}

	return names, nil
}
