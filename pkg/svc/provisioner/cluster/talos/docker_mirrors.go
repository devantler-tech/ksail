package talosprovisioner

import (
	"slices"

	talosconfigmanager "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/talos"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/registry"
	talosconfig "github.com/siderolabs/talos/pkg/machinery/config"
)

// clusterMirrors returns the mirrors in a running node's config that point at the registry
// containers KSail created for the cluster. The project files do not have those container names,
// so a node added later needs them from the cluster. Every other registry setting comes from the
// project files, because it can differ between control planes and workers. The containers have
// the logins themselves. Only Docker clusters have them.
func (p *Provisioner) clusterMirrors(
	clusterName string,
	running talosconfig.Provider,
) []talosconfigmanager.MirrorRegistry {
	if !p.isDockerProvider() || running == nil || running.RawV1Alpha1() == nil ||
		running.RawV1Alpha1().MachineConfig == nil {
		return nil
	}

	//nolint:staticcheck // MachineRegistries is deprecated but still functional in Talos v1.x
	configured := running.RawV1Alpha1().MachineConfig.MachineRegistries.RegistryMirrors
	specs := make([]registry.MirrorSpec, 0, len(configured))

	for host := range configured {
		specs = append(specs, registry.MirrorSpec{Host: host})
	}

	return slices.DeleteFunc(
		registry.BuildTalosMirrorRegistries(specs, clusterName),
		func(mirror talosconfigmanager.MirrorRegistry) bool {
			node := configured[mirror.Host]

			return node == nil || !slices.Equal(node.MirrorEndpoints, mirror.Endpoints)
		},
	)
}
