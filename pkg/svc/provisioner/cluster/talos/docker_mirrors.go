package talosprovisioner

import (
	"context"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/devantler-tech/ksail/v7/pkg/client/docker"
	talosconfigmanager "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/talos"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/registry"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	talosconfig "github.com/siderolabs/talos/pkg/machinery/config"
	"github.com/siderolabs/talos/pkg/machinery/config/types/v1alpha1"
)

// containerPort is a port at the end of a container name, which cannot have a colon.
var containerPort = regexp.MustCompile(`(\.[a-z0-9]+)-([0-9]+)$`)

// clusterMirror is the registry container that a cluster has for a registry host.
type clusterMirror struct {
	// address is where nodes reach the container.
	address string
	// unnamed is the address in the project files, without the name of the cluster. Nothing
	// answers there.
	unnamed string
	// exists reports whether the cluster has the container.
	exists bool
}

// in reports whether the addresses of a mirror have the one of the container.
func (m clusterMirror) in(endpoints []string) bool {
	return slices.Contains(endpoints, m.address) || slices.Contains(endpoints, m.unnamed)
}

// replaceIn puts the address of the container where the addresses have either form of it. It keeps it
// only once, because containerd rejects a mirror with the same address twice.
func (m clusterMirror) replaceIn(endpoints []string) []string {
	replaced := make([]string, 0, len(endpoints))

	for _, address := range endpoints {
		if address == m.unnamed {
			address = m.address
		}

		if !slices.Contains(replaced, address) {
			replaced = append(replaced, address)
		}
	}

	return replaced
}

// dockerMirrorConfigChanged compares the project's mirror settings before the
// machine config graft restores the live mirrors for in-place updates.
func (p *Provisioner) dockerMirrorConfigChanged(
	running talosconfig.Provider,
	role string,
) bool {
	if p.dockerClient == nil || !p.isDockerProvider() {
		return false
	}

	desired := p.talosConfigs.ControlPlane()
	if role == RoleWorker {
		desired = p.talosConfigs.Worker()
	}

	if desired == nil {
		return false
	}

	clusterName := p.resolveClusterName("")
	if cluster := running.K8sClusterConfig(); cluster != nil && cluster.ClusterName() != "" {
		clusterName = cluster.ClusterName()
	}

	return dockerMirrorsChanged(
		clusterName,
		legacyRegistryMirrors(running),
		legacyRegistryMirrors(desired),
	)
}

func dockerMirrorsChanged(
	clusterName string,
	running, desired map[string]*v1alpha1.RegistryMirrorConfig,
) bool {
	localRegistry := registry.LocalRegistryEndpoint(clusterName)

	for host, wanted := range desired {
		if wanted == nil {
			continue
		}

		alias := clusterMirror{
			address: mirrorAddress(clusterName, host),
			unnamed: mirrorAddress("", host),
		}
		if configuredMirrorChanged(alias, localRegistry, running[host], wanted) {
			return true
		}
	}

	for host, current := range running {
		if current == nil || desired[host] != nil {
			continue
		}

		if hasCustomMirrorSettings(
			current,
			mirrorAddress(clusterName, host),
			mirrorAddress("", host),
			localRegistry,
		) {
			return true
		}
	}

	return false
}

func configuredMirrorChanged(
	alias clusterMirror,
	localRegistry string,
	current, wanted *v1alpha1.RegistryMirrorConfig,
) bool {
	if current == nil {
		return true
	}

	// Docker create replaces the whole entry for a managed host with one generated
	// endpoint. The original project fields cannot be recovered from that entry,
	// and recreating with those same fields would generate it again.
	if len(current.MirrorEndpoints) == 1 &&
		!hasCustomMirrorSettings(current, alias.address, alias.unnamed, localRegistry) {
		return false
	}

	if current.SkipFallback() != wanted.SkipFallback() ||
		mirrorOverridesPath(current) != mirrorOverridesPath(wanted) {
		return true
	}

	return !slices.Equal(
		alias.replaceIn(current.MirrorEndpoints),
		alias.replaceIn(wanted.MirrorEndpoints),
	)
}

// The named mirror and local registry can come from create flags without a project entry.
func hasCustomMirrorSettings(
	current *v1alpha1.RegistryMirrorConfig,
	generatedEndpoints ...string,
) bool {
	return current.SkipFallback() || mirrorOverridesPath(current) || slices.ContainsFunc(
		current.MirrorEndpoints,
		func(address string) bool { return !slices.Contains(generatedEndpoints, address) },
	)
}

func mirrorOverridesPath(mirror *v1alpha1.RegistryMirrorConfig) bool {
	return mirror.MirrorOverridePath != nil && *mirror.MirrorOverridePath
}

// useClusterMirrors gives the configs for new nodes the addresses of the registry containers that
// KSail created for the cluster. The project files do not have the container names, and a running
// node can have wrong ones, when an older KSail added it. So the containers decide. Every other
// address and setting stays the way the project files have it. Only Docker clusters have them.
func (p *Provisioner) useClusterMirrors(
	ctx context.Context,
	clusterName string,
	running talosconfig.Provider,
	configs *talosconfigmanager.Configs,
) error {
	if !p.isDockerProvider() {
		return nil
	}

	containers, err := p.registryContainers(ctx, clusterName)
	if err != nil {
		return err
	}

	configured := []map[string][]string{
		mirrorEndpoints(running),
		mirrorEndpoints(configs.ControlPlane()),
		mirrorEndpoints(configs.Worker()),
	}
	mirrors := p.clusterMirrors(clusterName, configured, containers)

	err = configs.UpdateMirrorEndpoints(func(endpoints map[string][]string) {
		for host, mirror := range mirrors {
			setClusterMirror(endpoints, host, mirror)
		}

		copyLocalRegistry(endpoints, configured[0], registry.LocalRegistryEndpoint(clusterName))
	})
	if err != nil {
		return fmt.Errorf("set the registry mirrors: %w", err)
	}

	return nil
}

// clusterMirrors returns the mirrors of KSail by registry host, and warns about those that do not
// work.
func (p *Provisioner) clusterMirrors(
	clusterName string,
	configured []map[string][]string,
	containers map[string]container.Summary,
) map[string]clusterMirror {
	mirrors := map[string]clusterMirror{}

	for _, host := range mirrorHosts(clusterName, configured, containers) {
		name := registry.BuildRegistryName(clusterName, host)
		ctr, exists := containers[name]
		mirror := clusterMirror{
			address: mirrorAddress(clusterName, host),
			unnamed: mirrorAddress("", host),
			exists:  exists,
		}
		isUsed := slices.ContainsFunc(configured, func(endpoints map[string][]string) bool {
			return mirror.in(endpoints[host])
		})
		isConfigured := slices.ContainsFunc(configured, func(endpoints map[string][]string) bool {
			return len(endpoints[host]) > 0
		})

		if !exists && !isUsed {
			continue
		}

		mirrors[host] = mirror

		switch {
		case !exists:
			p.logf("  ⚠ The registry mirror for %s has no container in this cluster, so new nodes "+
				"do not use it. Recreate the cluster to add the mirror\n", host)
		case ctr.State != container.StateRunning && (isUsed || !isConfigured):
			p.logf(
				"  ⚠ The registry mirror for %s is stopped. Start the container %s\n",
				host,
				name,
			)
		}
	}

	return mirrors
}

// mirrorHosts returns the registry hosts of the configs and of the containers.
func mirrorHosts(
	clusterName string,
	configured []map[string][]string,
	containers map[string]container.Summary,
) []string {
	hosts := map[string]struct{}{}

	for _, endpoints := range configured {
		for host := range endpoints {
			hosts[host] = struct{}{}
		}
	}

	names := map[string]struct{}{}
	for host := range hosts {
		names[registry.BuildRegistryName(clusterName, host)] = struct{}{}
	}

	// A registry can be missing in every config that KSail reads here.
	for name, ctr := range containers {
		if _, known := names[name]; known {
			continue
		}

		labelled := ctr.Labels[docker.RegistryClusterLabelKey] == clusterName
		if host := registryHost(clusterName, name, labelled); host != "" {
			hosts[host] = struct{}{}
		}
	}

	return slices.Sorted(maps.Keys(hosts))
}

// registryHost returns the registry host of a container, or "" when its name does not tell. Without
// the label for the cluster, "dev-2-ghcr.io" can also belong to a cluster named "dev-2".
func registryHost(clusterName, containerName string, labelled bool) string {
	host, found := strings.CutPrefix(containerName, clusterName+"-")
	domain, _, isDomain := strings.Cut(host, ".")

	if !found || !isDomain || (!labelled && strings.Contains(domain, "-")) {
		return ""
	}

	return containerPort.ReplaceAllString(host, "$1:$2")
}

// setClusterMirror sets the address of a registry container, and keeps the other addresses.
func setClusterMirror(endpoints map[string][]string, host string, mirror clusterMirror) {
	addresses, configured := endpoints[host]

	switch {
	case !mirror.exists:
		addresses = slices.DeleteFunc(slices.Clone(addresses), func(address string) bool {
			return address == mirror.address || address == mirror.unnamed
		})
		if len(addresses) == 0 {
			delete(endpoints, host)

			return
		}
	case !configured:
		addresses = []string{mirror.address}
	case mirror.in(addresses):
		addresses = mirror.replaceIn(addresses)
	}

	endpoints[host] = addresses
}

// copyLocalRegistry gives a new node the addresses that lead to the local registry on the running
// nodes. KSail adds them when it creates the cluster, so the project files do not have them.
func copyLocalRegistry(endpoints, running map[string][]string, localRegistry string) {
	for host, addresses := range running {
		if _, configured := endpoints[host]; !configured &&
			slices.Contains(addresses, localRegistry) {
			endpoints[host] = addresses
		}
	}
}

// mirrorAddress returns the address of the registry container for a host.
func mirrorAddress(clusterName, host string) string {
	return registry.BuildTalosMirrorRegistries(
		[]registry.MirrorSpec{{Host: host}}, clusterName,
	)[0].Endpoints[0]
}

// mirrorEndpoints returns the addresses of each registry mirror in a node's config.
func mirrorEndpoints(config talosconfig.Provider) map[string][]string {
	mirrors := legacyRegistryMirrors(config)
	if mirrors == nil {
		return nil
	}

	endpoints := make(map[string][]string, len(mirrors))

	for host, mirror := range mirrors {
		if mirror != nil {
			endpoints[host] = mirror.MirrorEndpoints
		}
	}

	return endpoints
}

// legacyRegistryMirrors returns the mirror entries that the v1alpha1 graft replaces.
//
//nolint:staticcheck // MachineRegistries is deprecated but still functional in Talos v1.x
func legacyRegistryMirrors(config talosconfig.Provider) map[string]*v1alpha1.RegistryMirrorConfig {
	if config == nil {
		return nil
	}

	raw := config.RawV1Alpha1()
	if raw == nil || raw.MachineConfig == nil {
		return nil
	}

	return raw.MachineConfig.MachineRegistries.RegistryMirrors
}

// registryContainers returns the registry containers of a cluster by name. Containers from an
// older KSail do not say which cluster they belong to.
func (p *Provisioner) registryContainers(
	ctx context.Context,
	clusterName string,
) (map[string]container.Summary, error) {
	found, err := p.dockerClient.ContainerList(ctx, container.ListOptions{
		All:     true,
		Filters: filters.NewArgs(filters.Arg("label", docker.RegistryLabelKey)),
	})
	if err != nil {
		return nil, fmt.Errorf("list the registry containers: %w", err)
	}

	containers := map[string]container.Summary{}

	for _, ctr := range found {
		owner := ctr.Labels[docker.RegistryClusterLabelKey]
		if owner != "" && owner != clusterName {
			continue
		}

		for _, name := range ctr.Names {
			containers[strings.TrimPrefix(name, "/")] = ctr
		}
	}

	return containers, nil
}
