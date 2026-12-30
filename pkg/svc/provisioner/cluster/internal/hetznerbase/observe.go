package hetznerbase

import (
	"context"
	"fmt"
	"strings"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provider"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	"github.com/hetznercloud/hcloud-go/v2/hcloud"
)

// ObserveNodes is shared by the native K3s and kubeadm provisioners.
func (b *Base) ObserveNodes(
	ctx context.Context, name string, _ *v1alpha1.ClusterSpec,
) (*clusterupdate.NodeObservation, error) {
	lister, ok := b.Infra.(provider.NodeLister)
	if !ok {
		return nil, provider.ErrProviderUnavailable
	}

	return ObserveServers(ctx, lister, b.ResolveName(name))
}

// ObserveServers reads the KSail-owned servers of one cluster. Talos uses the
// same provider labels and node roles as K3s and kubeadm.
func ObserveServers(
	ctx context.Context, lister provider.NodeLister, name string,
) (*clusterupdate.NodeObservation, error) {
	if lister == nil || name == "" {
		return nil, provider.ErrProviderUnavailable
	}

	nodes, err := lister.ListNodes(ctx, name)
	if err != nil {
		return nil, fmt.Errorf("list Hetzner servers: %w", err)
	}

	observed, err := clusterupdate.ObserveServerNodes(
		nodes, string(hcloud.ServerStatusRunning), string(hcloud.ServerStatusOff),
	)
	if err != nil {
		return nil, fmt.Errorf("count Hetzner servers: %w", err)
	}

	observed.ControlPlaneServerType = observedServerType(nodes, "control-plane")
	observed.WorkerServerType = observedServerType(nodes, "worker")

	return observed, nil
}

// The CLI can show a representative mismatch during a rollout. Here the
// reported type must be true of every server of that role.
func observedServerType(nodes []provider.NodeInfo, role string) string {
	var serverType string

	for _, node := range nodes {
		if node.Role != role {
			continue
		}

		if node.ServerType == "" ||
			(serverType != "" && !strings.EqualFold(serverType, node.ServerType)) {
			return ""
		}

		serverType = node.ServerType
	}

	return serverType
}
