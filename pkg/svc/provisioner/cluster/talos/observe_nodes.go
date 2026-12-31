package talosprovisioner

import (
	"context"
	"fmt"
	"strings"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provider"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/internal/hetznerbase"
	"github.com/devantler-tech/ksail/v7/pkg/svc/versionresolver"
	"github.com/siderolabs/omni/client/api/omni/specs"
)

// ObserveNodes reads the provider's inventory once. GetCurrentConfig also merges
// defaults and saved settings, which cannot establish the state of a live cluster.
func (p *Provisioner) ObserveNodes(
	ctx context.Context,
	name string,
	desired *v1alpha1.ClusterSpec,
) (*clusterupdate.NodeObservation, error) {
	clusterName := p.resolveClusterName(name)

	if p.hetznerOpts != nil {
		observed, err := hetznerbase.ObserveServers(ctx, p.infraProvider, clusterName)

		return observed, p.maskErr(err)
	}

	if p.omniOpts != nil {
		return p.observeOmniNodes(ctx, clusterName)
	}

	docker, err := p.dockerNodeProvider()
	if err != nil {
		return nil, err
	}

	nodes, err := docker.ListNodes(ctx, clusterName)
	if err != nil {
		return nil, fmt.Errorf("list Talos containers: %w", p.maskErr(err))
	}

	observed, err := clusterupdate.ObserveDockerNodes(
		nodes,
		talosTypeFromRole(RoleControlPlane),
		RoleWorker,
	)
	if err != nil {
		return nil, fmt.Errorf("count Talos containers: %w", err)
	}

	if desired != nil && desired.Talos.Version != "" {
		observed.TalosVersion = observedImageVersion(nodes)
	}

	return observed, nil
}

// Docker nodes cannot upgrade Talos in place. Only a common, readable Talos
// image tag identifies a single release for the cluster.
func observedImageVersion(nodes []provider.NodeInfo) string {
	var version string

	for _, node := range nodes {
		tag := clusterupdate.ExtractTag(node.Image)
		if !strings.HasPrefix(node.Image, talosImageRepository+":") ||
			(version != "" && tag != version) {
			return ""
		}

		_, err := versionresolver.ParseVersion(tag)
		if err != nil {
			return ""
		}

		version = tag
	}

	return version
}

func (p *Provisioner) observeOmniNodes(
	ctx context.Context,
	name string,
) (*clusterupdate.NodeObservation, error) {
	if p.infraProvider == nil {
		return nil, provider.ErrProviderUnavailable
	}

	nodes, err := p.infraProvider.ListNodes(ctx, name)
	if err != nil {
		return nil, fmt.Errorf("list Omni nodes: %w", p.maskErr(err))
	}

	observed, err := clusterupdate.ObserveServerNodes(
		nodes,
		specs.ClusterMachineStatusSpec_RUNNING.String(),
		specs.ClusterMachineStatusSpec_POWERED_OFF.String(),
	)
	if err != nil {
		return nil, fmt.Errorf("count Omni nodes: %w", err)
	}

	return observed, nil
}
