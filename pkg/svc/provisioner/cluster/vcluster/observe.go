package vclusterprovisioner

import (
	"context"
	"fmt"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provider"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
)

// ObserveNodes reports stopped Vind containers. The chart chooses the topology,
// so ClusterSpec worker and control-plane counts cannot establish drift here.
func (p *Provisioner) ObserveNodes(
	ctx context.Context, name string, _ *v1alpha1.ClusterSpec,
) (*clusterupdate.NodeObservation, error) {
	if p.infraProvider == nil {
		return nil, provider.ErrProviderUnavailable
	}

	nodes, err := p.infraProvider.ListNodes(ctx, p.resolveName(name))
	if err != nil {
		return nil, fmt.Errorf("list vCluster nodes: %w", err)
	}

	observed, err := clusterupdate.ObserveDockerNodes(
		nodes,
		"control-plane",
		"worker",
		"load-balancer",
	)
	if err != nil {
		return nil, fmt.Errorf("observe vCluster nodes: %w", err)
	}

	observed.SkipCounts = true

	return observed, nil
}
