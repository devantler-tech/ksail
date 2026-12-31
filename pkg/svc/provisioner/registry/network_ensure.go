package registry

import (
	"context"
	"fmt"
	"io"
	"strings"

	dockerclient "github.com/devantler-tech/ksail/v7/pkg/client/docker"
	"github.com/devantler-tech/ksail/v7/pkg/notify"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/api/types/network"
)

// DefaultNetworkMTU is the default MTU for Docker bridge networks.
// Required by the Talos SDK's Reflect() function which reads
// com.docker.network.driver.mtu to parse network state.
const DefaultNetworkMTU = "1500"

// NestedNetworkMTU is the MTU for cluster networks created inside a DinD environment
// (the Kubernetes provider). The DinD pod sits behind the host cluster's pod network
// (and, on CI, possibly a tunnel/NAT), so a 1500 MTU drops large packets (e.g. TLS
// handshakes from pull-through mirrors to upstream registries). It matches the DinD
// daemon's lowered bridge MTU. Keep in sync with kubernetesprovider's dindMTU.
const NestedNetworkMTU = "1400"

// networkOptionTrue is the value Docker and Talos read as an enabled network label or option.
const networkOptionTrue = "true"

// Labels on every network EnsureNetwork creates. The Talos SDK reads them, and RemoveOwnedNetwork
// uses them to tell its own networks from others.
const (
	networkOwnedLabel       = "talos.owned"
	networkClusterNameLabel = "talos.cluster.name"
)

// EnsureNetwork creates a Docker network if it doesn't already exist.
// This is used to pre-create the cluster network before registry setup, allowing
// registry containers to be connected and accessible via Docker DNS when nodes start
// pulling images during boot. The network is created with Talos-compatible labels and
// CIDR so the Talos SDK recognizes and reuses it when creating the cluster. An empty
// mtu falls back to DefaultNetworkMTU.
func EnsureNetwork(
	ctx context.Context,
	dockerClient dockerclient.Client,
	networkName string,
	networkCIDR string,
	mtu string,
	writer io.Writer,
) error {
	exists, err := networkExists(ctx, dockerClient, networkName, writer)
	if err != nil {
		return err
	}

	if exists {
		return nil
	}

	return createDockerNetwork(ctx, dockerClient, networkName, networkCIDR, mtu, writer)
}

// networkExists checks if a Docker network with the given name already exists.
func networkExists(
	ctx context.Context,
	dockerClient dockerclient.Client,
	networkName string,
	writer io.Writer,
) (bool, error) {
	networks, err := dockerClient.NetworkList(ctx, network.ListOptions{
		Filters: filters.NewArgs(filters.Arg("name", networkName)),
	})
	if err != nil {
		return false, fmt.Errorf("failed to list networks: %w", err)
	}

	for _, nw := range networks {
		if nw.Name == networkName {
			notify.WriteMessage(notify.Message{
				Type:    notify.ActivityType,
				Content: "network '%s' already exists",
				Writer:  writer,
				Args:    []any{networkName},
			})

			return true, nil
		}
	}

	return false, nil
}

// createDockerNetwork creates a Docker network with Talos-compatible configuration.
func createDockerNetwork(
	ctx context.Context,
	dockerClient dockerclient.Client,
	networkName string,
	networkCIDR string,
	mtu string,
	writer io.Writer,
) error {
	notify.WriteMessage(notify.Message{
		Type:    notify.ActivityType,
		Content: "creating network '%s'",
		Writer:  writer,
		Args:    []any{networkName},
	})

	createOptions := buildNetworkCreateOptions(networkName, networkCIDR, mtu)

	_, err := dockerClient.NetworkCreate(ctx, networkName, createOptions)
	if err != nil {
		return fmt.Errorf("failed to create network: %w", err)
	}

	return nil
}

// buildNetworkCreateOptions constructs the Docker network creation configuration
// with Talos-compatible labels, CIDR, and bridge options. An empty mtu defaults to
// DefaultNetworkMTU.
func buildNetworkCreateOptions(networkName, networkCIDR, mtu string) network.CreateOptions {
	if mtu == "" {
		mtu = DefaultNetworkMTU
	}

	createOptions := network.CreateOptions{
		Driver: "bridge",
		// Use Talos labels so the SDK recognizes this as a Talos network.
		Labels: map[string]string{
			networkOwnedLabel:       networkOptionTrue,
			networkClusterNameLabel: networkName,
		},
		// Enable container name DNS resolution and set MTU. The MTU option is required
		// by the Talos SDK's Reflect() function which reads com.docker.network.driver.mtu
		// to parse network state; without it strconv.Atoi("") fails during deletion.
		Options: map[string]string{
			"com.docker.network.bridge.enable_icc":           networkOptionTrue,
			"com.docker.network.bridge.enable_ip_masquerade": networkOptionTrue,
			"com.docker.network.driver.mtu":                  mtu,
		},
	}

	if networkCIDR != "" {
		createOptions.IPAM = &network.IPAM{
			Config: []network.IPAMConfig{
				{
					Subnet: networkCIDR,
				},
			},
		}
	}

	return createOptions
}

// RemoveOwnedNetwork removes the Docker network that EnsureNetwork created under this name, and
// leaves every other network alone. It tells its own networks by the labels EnsureNetwork sets, so
// a network the user or another tool made is never removed, whatever its name.
//
// A network that a container is still attached to is kept, and the user is told which containers
// hold it. Stopped containers count: Docker itself would remove the network under them, and they
// could not start again.
func RemoveOwnedNetwork(
	ctx context.Context,
	dockerClient dockerclient.Client,
	networkName string,
	writer io.Writer,
) error {
	// Docker's name filter also matches parts of a name, so the exact name is checked below.
	networks, err := dockerClient.NetworkList(ctx, network.ListOptions{
		Filters: filters.NewArgs(filters.Arg("name", networkName)),
	})
	if err != nil {
		return fmt.Errorf("failed to list networks: %w", err)
	}

	for _, candidate := range networks {
		if candidate.Name != networkName || !isOwnedNetwork(candidate.Labels, networkName) {
			continue
		}

		err = removeUnusedNetwork(ctx, dockerClient, candidate.ID, networkName, writer)
		if err != nil {
			return err
		}
	}

	return nil
}

// isOwnedNetwork reports whether the labels are the ones buildNetworkCreateOptions sets.
func isOwnedNetwork(labels map[string]string, networkName string) bool {
	return labels[networkOwnedLabel] == networkOptionTrue &&
		labels[networkClusterNameLabel] == networkName
}

// removeUnusedNetwork removes the network unless a container, running or stopped, is attached.
// It asks for the network by ID and by name: Docker records the ID on a container only when it
// starts, so one that was created and never started is found by the name alone.
func removeUnusedNetwork(
	ctx context.Context,
	dockerClient dockerclient.Client,
	networkID string,
	networkName string,
	writer io.Writer,
) error {
	attached, err := dockerClient.ContainerList(ctx, container.ListOptions{
		All: true,
		Filters: filters.NewArgs(
			filters.Arg("network", networkID),
			filters.Arg("network", networkName),
		),
	})
	if err != nil {
		return fmt.Errorf("failed to list containers on network %q: %w", networkName, err)
	}

	if len(attached) > 0 {
		names := make([]string, 0, len(attached))
		for _, summary := range attached {
			names = append(names, containerDisplayName(summary))
		}

		notify.WriteMessage(notify.Message{
			Type:    notify.WarningType,
			Content: "kept network '%s': still used by %s",
			Writer:  writer,
			Args:    []any{networkName, strings.Join(names, ", ")},
		})

		return nil
	}

	notify.WriteMessage(notify.Message{
		Type:    notify.ActivityType,
		Content: "deleting network '%s'",
		Writer:  writer,
		Args:    []any{networkName},
	})

	err = dockerClient.NetworkRemove(ctx, networkID)
	if err != nil {
		return fmt.Errorf("failed to remove network %q: %w", networkName, err)
	}

	return nil
}

// containerDisplayName is the container's name as `docker ps` shows it, or its ID without one.
func containerDisplayName(summary container.Summary) string {
	if len(summary.Names) == 0 {
		return summary.ID
	}

	return strings.TrimPrefix(summary.Names[0], "/")
}
