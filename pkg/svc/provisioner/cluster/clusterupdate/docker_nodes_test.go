package clusterupdate_test

import (
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/svc/provider"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestObserveDockerNodes(t *testing.T) {
	t.Parallel()

	nodes := []provider.NodeInfo{
		{Name: "s", Role: "server", State: "running"},
		{Name: "a", Role: "agent", State: "running"},
		{Name: "b", Role: "agent", State: "exited"},
		{Name: "lb", Role: "loadbalancer", State: "exited"},
	}

	got, err := clusterupdate.ObserveDockerNodes(nodes, "server", "agent", "loadbalancer")
	require.NoError(t, err)
	assert.Equal(t, &clusterupdate.NodeObservation{ControlPlanes: 1, Workers: 2, Stopped: 1}, got)

	_, err = clusterupdate.ObserveDockerNodes(nodes, "server", "agent")
	require.Error(t, err, "only ignore explicit non-node roles")
}

func TestObserveDockerNodesRejectsIncompleteInventory(t *testing.T) {
	t.Parallel()

	server := provider.NodeInfo{Name: "s", Role: "server", State: "running"}

	for name, nodes := range map[string][]provider.NodeInfo{
		"empty":            nil,
		"no control plane": {{Name: "w", Role: "agent", State: "running"}},
		"blank name":       {server, {Role: "agent", State: "running"}},
		"duplicate name":   {server, server},
		"unknown role":     {server, {Name: "w", Role: "other", State: "running"}},
		"no state":         {server, {Name: "w", Role: "agent"}},
		"still starting":   {server, {Name: "w", Role: "agent", State: "created"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			got, err := clusterupdate.ObserveDockerNodes(nodes, "server", "agent")
			require.Error(t, err)
			assert.Nil(t, got)
		})
	}
}
