package clusterupdate

import (
	"errors"
	"slices"

	"github.com/devantler-tech/ksail/v7/pkg/svc/provider"
)

var errIncompleteNodes = errors.New("incomplete or changing node inventory")

// ObserveDockerNodes counts stopped containers as existing nodes, so a stopped worker is
// never mistaken for a missing one. Only known helper containers may be skipped.
func ObserveDockerNodes(
	nodes []provider.NodeInfo,
	controlPlaneRole, workerRole string,
	ignoredRoles ...string,
) (*NodeObservation, error) {
	stopped := []string{"exited", "paused", "dead", "stopped"}

	return observeNodes(nodes, controlPlaneRole, workerRole, "running", stopped, ignoredRoles)
}

// ObserveServerNodes counts the normalized roles returned by the Hetzner and Omni
// providers. A machine transitioning between power states needs a later poll.
func ObserveServerNodes(
	nodes []provider.NodeInfo, running, stopped string,
) (*NodeObservation, error) {
	return observeNodes(nodes, "control-plane", "worker", running, []string{stopped}, nil)
}

func observeNodes(
	nodes []provider.NodeInfo,
	controlPlaneRole, workerRole, running string,
	stopped, ignoredRoles []string,
) (*NodeObservation, error) {
	seen := make(map[string]bool, len(nodes))
	observed := &NodeObservation{}

	for _, node := range nodes {
		if node.Name == "" || seen[node.Name] {
			return nil, errIncompleteNodes
		}

		seen[node.Name] = true

		switch node.Role {
		case controlPlaneRole:
			observed.ControlPlanes++
		case workerRole:
			observed.Workers++
		default:
			if slices.Contains(ignoredRoles, node.Role) {
				continue
			}

			return nil, errIncompleteNodes
		}

		counted, known := powerState(node.State, running, stopped)
		if !known {
			return nil, errIncompleteNodes
		}

		observed.Stopped += counted
	}

	if observed.ControlPlanes == 0 {
		return nil, errIncompleteNodes
	}

	return observed, nil
}

func powerState(state, running string, stopped []string) (int32, bool) {
	if state == running {
		return 0, true
	}

	return 1, slices.Contains(stopped, state)
}
