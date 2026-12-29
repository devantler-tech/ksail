package talosprovisioner

import (
	"slices"
	"strings"

	clientconfig "github.com/siderolabs/talos/pkg/machinery/client/config"
)

// OpenClusterTalosconfig opens the talosconfig at path with clusterName's context
// selected. The file holds one context per cluster, and its current context is the
// cluster that was created or chosen last, whose certificates no other cluster
// accepts. The file itself is not changed.
//
// An empty path means the default location. The current context is kept when it
// belongs to clusterName, and when no context does.
func OpenClusterTalosconfig(path, clusterName string) (*clientconfig.Config, error) {
	config, err := clientconfig.Open(path)
	if err != nil {
		return nil, err //nolint:wrapcheck // Callers add their own context.
	}

	config.Context = clusterTalosContext(config, clusterName)

	return config, nil
}

// clusterTalosContext returns the name of the context to use for clusterName. A
// cluster can own several, because Talos's Merge adds `<name>-<n>` when a context
// of a deleted cluster was left behind. The current one is then the best choice,
// next the one with the cluster's exact name, and last the newest renamed one.
func clusterTalosContext(config *clientconfig.Config, clusterName string) string {
	if clusterName == "" ||
		isClusterTalosContext(config.Context, config.Contexts[config.Context], clusterName) {
		return config.Context
	}

	if config.Contexts[clusterName] != nil {
		return clusterName
	}

	var owned []string

	for name, talosContext := range config.Contexts {
		if isClusterTalosContext(name, talosContext, clusterName) {
			owned = append(owned, name)
		}
	}

	if len(owned) == 0 {
		return config.Context
	}

	// `-10` is newer than `-9`, so the longer name wins before the later one.
	return slices.MaxFunc(owned, func(left, right string) int {
		if len(left) != len(right) {
			return len(left) - len(right)
		}

		return strings.Compare(left, right)
	})
}
