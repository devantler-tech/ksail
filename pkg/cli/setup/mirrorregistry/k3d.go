package mirrorregistry

import (
	"context"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	dockerclient "github.com/devantler-tech/ksail/v7/pkg/client/docker"
	k3dconfigmanager "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/k3d"
	k3dprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/k3d"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/registry"
	"github.com/k3d-io/k3d/v5/pkg/config/v1alpha5"
)

// k3dRegistryActionFn is the function signature for K3d registry actions.
type k3dRegistryActionFn func(
	context.Context,
	*v1alpha5.SimpleConfig,
	string,
	dockerclient.Client,
	io.Writer,
) error

// runK3dRegistryAction creates and configures registry containers.
func runK3dRegistryAction(
	execCtx context.Context,
	ctx *Context,
	dockerClient dockerclient.Client,
) error {
	// Setup registries
	err := runK3DRegistrySetup(
		execCtx,
		ctx,
		dockerClient,
		"setup k3d registries",
		k3dprovisioner.SetupRegistries,
	)
	if err != nil {
		return err
	}

	// Wait for registries to become ready before network connection.
	// Filter out the local registry since it's managed separately and has a different container name.
	clusterName := k3dconfigmanager.ResolveClusterName(ctx.ClusterCfg, ctx.K3dConfig)
	registryInfos := filterOutLocalRegistry(
		k3dprovisioner.ExtractRegistriesFromConfig(ctx.K3dConfig, clusterName),
	)
	writer := ctx.Cmd.OutOrStdout()

	return WaitForRegistriesReady(execCtx, dockerClient, registryInfos, writer)
}

// runK3dNetworkAction creates the Docker network for K3d.
func runK3dNetworkAction(
	execCtx context.Context,
	ctx *Context,
	dockerClient dockerclient.Client,
) error {
	clusterName := k3dconfigmanager.ResolveClusterName(ctx.ClusterCfg, ctx.K3dConfig)
	networkName := k3dconfigmanager.ResolveNetworkName(clusterName)
	writer := ctx.Cmd.OutOrStdout()

	// For K3d, we don't need to specify a CIDR as K3d manages its own network settings.
	return EnsureDockerNetworkExists(execCtx, dockerClient, networkName, "", writer)
}

// runK3dConnectAction connects registries to the Docker network.
func runK3dConnectAction(
	execCtx context.Context,
	ctx *Context,
	dockerClient dockerclient.Client,
) error {
	return runK3DRegistrySetup(
		execCtx,
		ctx,
		dockerClient,
		"connect k3d registries to network",
		k3dprovisioner.ConnectRegistriesToNetwork,
	)
}

func runK3DRegistrySetup(
	execCtx context.Context,
	ctx *Context,
	dockerClient dockerclient.Client,
	description string,
	action k3dRegistryActionFn,
) error {
	if action == nil {
		return nil
	}

	targetName := k3dconfigmanager.ResolveClusterName(ctx.ClusterCfg, ctx.K3dConfig)
	writer := ctx.Cmd.OutOrStdout()

	err := action(execCtx, ctx.K3dConfig, targetName, dockerClient, writer)
	if err != nil {
		return fmt.Errorf("failed to %s: %w", description, err)
	}

	return nil
}

// PrepareK3dConfigWithMirrors prepares the K3d config by setting up mirror registries.
// When local registry is enabled, it configures K3d's native registry support via
// Registries.Create, which automatically handles DNS resolution, network connectivity,
// and cluster lifecycle integration.
// Returns true if registry configuration is needed, false otherwise.
func PrepareK3dConfigWithMirrors(
	clusterCfg *v1alpha1.Cluster,
	k3dConfig *v1alpha5.SimpleConfig,
	mirrorSpecs []registry.MirrorSpec,
) bool {
	if clusterCfg.Spec.Cluster.Distribution != v1alpha1.DistributionK3s || k3dConfig == nil {
		return false
	}

	clusterName := k3dconfigmanager.ResolveClusterName(clusterCfg, k3dConfig)
	original := k3dConfig.Registries.Config

	hostEndpoints := k3dconfigmanager.ParseRegistryConfig(original)

	// Older versions of project init wrote the default name, whatever the cluster was called.
	renameMirrorEndpoints(hostEndpoints, k3dconfigmanager.DefaultClusterName, clusterName)

	// Use cluster name as prefix for mirror registries
	updatedMap, _ := registry.BuildHostEndpointMap(mirrorSpecs, clusterName, hostEndpoints)

	// Configure K3d-native local registry when local registry is enabled.
	// K3d's Registries.Create automatically:
	// - Creates the registry container with proper K3d labels
	// - Sets up DNS resolution so workloads can access the registry by name
	// - Connects the registry to the cluster network
	// - Manages the registry lifecycle with the cluster
	if clusterCfg.Spec.Cluster.LocalRegistry.Enabled() {
		configureK3dNativeLocalRegistry(clusterCfg, k3dConfig, clusterName, updatedMap)
	}

	if len(updatedMap) == 0 {
		return false
	}

	rendered := registry.RenderK3dMirrorConfig(updatedMap)

	if strings.TrimSpace(rendered) == strings.TrimSpace(original) {
		return strings.TrimSpace(original) != ""
	}

	k3dConfig.Registries.Config = rendered

	return true
}

// RenameK3dMirrors points the nodes at the mirrors of newName instead of those of oldName. Mirror
// containers are named after the cluster, so a renamed cluster would otherwise look for mirrors
// that do not exist and pull every image from the internet.
func RenameK3dMirrors(k3dConfig *v1alpha5.SimpleConfig, oldName, newName string) {
	hostEndpoints := k3dconfigmanager.ParseRegistryConfig(k3dConfig.Registries.Config)

	if renameMirrorEndpoints(hostEndpoints, oldName, newName) {
		k3dConfig.Registries.Config = registry.RenderK3dMirrorConfig(hostEndpoints)
	}
}

// renameMirrorEndpoints changes the endpoints that KSail generated for oldName and leaves all
// others alone. It reports whether it changed any.
func renameMirrorEndpoints(hostEndpoints map[string][]string, oldName, newName string) bool {
	if oldName == newName {
		return false
	}

	renamed := false

	for host, endpoints := range hostEndpoints {
		oldMirror := mirrorEndpoint(oldName, host)

		for index, endpoint := range endpoints {
			if endpoint == oldMirror {
				endpoints[index] = mirrorEndpoint(newName, host)
				renamed = true
			}
		}
	}

	return renamed
}

// mirrorEndpoint returns the address KSail writes for a cluster's mirror of host.
func mirrorEndpoint(clusterName, host string) string {
	return "http://" + net.JoinHostPort(
		registry.BuildRegistryName(clusterName, host),
		strconv.Itoa(dockerclient.DefaultRegistryPort),
	)
}

// filterOutLocalRegistry removes entries for the local registry from the registry list.
// The local registry is managed separately by K3d's native registry management.
// Checks for both cluster-prefixed names (e.g., k3d-default-local-registry) and
// entries containing "local-registry" in their name.
func filterOutLocalRegistry(registries []registry.Info) []registry.Info {
	if len(registries) == 0 {
		return registries
	}

	filtered := make([]registry.Info, 0, len(registries))

	for _, reg := range registries {
		// Skip any registry that contains the local registry base name
		if strings.Contains(reg.Host, registry.LocalRegistryBaseName) ||
			strings.Contains(reg.Name, registry.LocalRegistryBaseName) {
			continue
		}

		filtered = append(filtered, reg)
	}

	return filtered
}

// configureK3dNativeLocalRegistry sets up K3d's native local registry support.
// This configures Registries.Create so K3d automatically manages the registry container.
// The registry container name is prefixed with the cluster name for uniqueness.
func configureK3dNativeLocalRegistry(
	clusterCfg *v1alpha1.Cluster,
	k3dConfig *v1alpha5.SimpleConfig,
	clusterName string,
	hostEndpoints map[string][]string,
) {
	// Use cluster-prefixed registry name for uniqueness
	registryName := registry.BuildLocalRegistryName(clusterName)

	// Determine the host port from config or use default.
	// Priority: existing k3d config > ksail config > default
	// Note: k3d.yaml hostPort is checked first because ksail's LocalRegistryOpts
	// may not be properly populated due to YAML marshal/unmarshal asymmetry.
	hostPort := int(v1alpha1.DefaultLocalRegistryPort)

	if k3dConfig.Registries.Create != nil && k3dConfig.Registries.Create.HostPort != "" {
		existingPort, err := strconv.Atoi(k3dConfig.Registries.Create.HostPort)
		if err == nil && existingPort > 0 {
			hostPort = existingPort
		}
	} else if clusterCfg.Spec.Cluster.LocalRegistry.Enabled() {
		hostPort = int(clusterCfg.Spec.Cluster.LocalRegistry.ResolvedPort())
	}

	// The new name below replaces the one in the file, so a registry with the old name is
	// never created, and a mirror of it would only crash and restart.
	if previous := k3dConfig.Registries.Create; previous != nil && previous.Name != registryName {
		delete(hostEndpoints, net.JoinHostPort(
			previous.Name,
			strconv.Itoa(dockerclient.DefaultRegistryPort),
		))
	}

	// Configure K3d to create and manage the local registry.
	// Container is named with cluster prefix (e.g., "k3d-default-local-registry").
	k3dConfig.Registries.Create = &v1alpha5.SimpleConfigRegistryCreateConfig{
		Name:     registryName,
		Host:     dockerclient.RegistryHostIP,
		HostPort: strconv.Itoa(hostPort),
		Image:    dockerclient.RegistryImageName,
	}

	// Also configure the containerd mirror so nodes can pull images.
	// K3d Registries.Create uses the name directly without any prefix.
	registryHost := net.JoinHostPort(
		registryName,
		strconv.Itoa(dockerclient.DefaultRegistryPort),
	)
	registryEndpoint := "http://" + registryHost

	if _, exists := hostEndpoints[registryHost]; !exists {
		hostEndpoints[registryHost] = []string{registryEndpoint}
	}

	addPushAddress(clusterCfg, hostPort, registryEndpoint, hostEndpoints)
}

// addPushAddress leads the nodes from the address where the user pushes images to the registry.
func addPushAddress(
	clusterCfg *v1alpha1.Cluster,
	hostPort int,
	registryEndpoint string,
	hostEndpoints map[string][]string,
) {
	if clusterCfg.Spec.Cluster.LocalRegistry.IsExternal() {
		return
	}

	pushHost := net.JoinHostPort(
		clusterCfg.Spec.Cluster.LocalRegistry.ResolvedHost(),
		strconv.Itoa(hostPort),
	)
	if _, exists := hostEndpoints[pushHost]; !exists {
		hostEndpoints[pushHost] = []string{registryEndpoint}
	}
}
