package mirrorregistry

import (
	"net"
	"strconv"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	talosconfigmanager "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/talos"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/registry"
)

// localRegistryAddress returns the address where the user pushes images to the local registry, such
// as localhost:5050. It is empty without a local registry in Docker.
//
// On a node, localhost is the node itself. So every node needs an entry that sends this address to
// the registry container, like the entries for the mirrors of public registries.
func localRegistryAddress(clusterCfg *v1alpha1.Cluster) string {
	local := clusterCfg.Spec.Cluster.LocalRegistry
	if !local.Enabled() || local.IsExternal() {
		return ""
	}

	return net.JoinHostPort(local.ResolvedHost(), strconv.Itoa(int(local.ResolvedPort())))
}

// localRegistryEntries returns the entry for the nodes of the cluster, or none without a local
// registry.
func localRegistryEntries(
	clusterCfg *v1alpha1.Cluster,
	clusterName string,
) []registry.MirrorEntry {
	address := localRegistryAddress(clusterCfg)
	if address == "" {
		return nil
	}

	return []registry.MirrorEntry{registry.BuildLocalRegistryEntry(clusterName, address)}
}

// applyLocalRegistryToTalos adds the entry for the local registry to the machine configs.
func applyLocalRegistryToTalos(
	clusterCfg *v1alpha1.Cluster,
	talosConfig *talosconfigmanager.Configs,
	clusterName string,
) {
	if talosConfig == nil {
		return
	}

	entries := localRegistryEntries(clusterCfg, clusterName)
	mirrors := make([]talosconfigmanager.MirrorRegistry, 0, len(entries))

	for _, entry := range entries {
		mirrors = append(mirrors, talosconfigmanager.MirrorRegistry{
			Host:      entry.Host,
			Endpoints: []string{entry.Endpoint},
		})
	}

	_ = talosConfig.ApplyMirrorRegistries(mirrors)
}
