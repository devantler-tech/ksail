package kindprovisioner

import (
	"context"
	"fmt"
	"strconv"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	"sigs.k8s.io/kind/pkg/apis/config/v1alpha4"
)

// Update attempts to apply configuration changes to a running Kind cluster.
//
// Kind does NOT support in-place node modifications:
//   - Cannot add/remove control-plane nodes
//   - Cannot add/remove worker nodes
//   - Cannot change networking configuration
//   - Cannot modify containerd registry config
//
// The only updates possible are at the Kubernetes level (Helm components),
// which are handled by the installer layer, not the provisioner.
//
// For any structural Kind changes, this method returns RecreateRequired.
func (k *Provisioner) Update(
	ctx context.Context,
	name string,
	oldSpec, newSpec *v1alpha1.ClusterSpec,
	_ clusterupdate.UpdateOptions,
) (*clusterupdate.UpdateResult, error) {
	diff, err := k.DiffConfig(ctx, name, oldSpec, newSpec)
	if err != nil {
		return nil, fmt.Errorf("failed to compute config diff: %w", err)
	}

	// Kind cannot apply any structural changes in-place.
	// Component changes (Helm) are handled by the installer layer.
	return diff, nil
}

// DiffConfig computes configuration differences for Kind clusters.
// Since Kind doesn't support node-level changes, most changes are classified
// as RecreateRequired. Of kind.yaml, only the number of nodes is compared with the
// running cluster.
func (k *Provisioner) DiffConfig(
	ctx context.Context,
	name string,
	oldSpec, newSpec *v1alpha1.ClusterSpec,
) (*clusterupdate.UpdateResult, error) {
	// Kind clusters require recreation for most structural changes.
	result, ok := clusterupdate.NewDiffResult(oldSpec, newSpec)
	if !ok {
		return result, nil
	}

	// MirrorsDir change requires recreate (containerd config is baked in)
	if oldSpec.Vanilla.MirrorsDir != newSpec.Vanilla.MirrorsDir {
		result.RecreateRequired = append(result.RecreateRequired, clusterupdate.Change{
			Field:    "vanilla.mirrorsDir",
			OldValue: oldSpec.Vanilla.MirrorsDir,
			NewValue: newSpec.Vanilla.MirrorsDir,
			Category: clusterupdate.ChangeCategoryRecreateRequired,
			Reason:   "Kind containerd registry mirrors are configured at cluster creation",
		})
	}

	nodeChanges, err := k.nodeCountChanges(ctx, name)
	if err != nil {
		return nil, err
	}

	result.RecreateRequired = append(result.RecreateRequired, nodeChanges...)

	return result, nil
}

// nodeCountChanges compares the number of nodes in the config with the nodes of the cluster.
// Stopped nodes count: they are still part of it.
func (k *Provisioner) nodeCountChanges(
	ctx context.Context,
	name string,
) ([]clusterupdate.Change, error) {
	if k.nested || k.infraProvider == nil || k.kindConfig == nil {
		return nil, nil
	}

	nodes, err := k.infraProvider.ListNodes(ctx, setName(name, k.kindConfig.Name))
	if err != nil {
		return nil, fmt.Errorf("list Kind nodes: %w", err)
	}

	runningControlPlanes, runningWorkers := 0, 0

	for _, node := range nodes {
		switch v1alpha4.NodeRole(node.Role) {
		case v1alpha4.ControlPlaneRole:
			runningControlPlanes++
		case v1alpha4.WorkerRole:
			runningWorkers++
		}
	}

	// Every Kind cluster has a control plane. Without one, there is no cluster to compare with.
	if runningControlPlanes == 0 {
		return nil, nil
	}

	controlPlanes, workers := configuredNodeCounts(k.kindConfig)

	return append(
		nodeCountChange("vanilla.controlPlanes", runningControlPlanes, controlPlanes),
		nodeCountChange("vanilla.workers", runningWorkers, workers)...,
	), nil
}

// configuredNodeCounts returns how many control planes and workers Kind creates from config.
func configuredNodeCounts(config *v1alpha4.Cluster) (int, int) {
	// Kind creates one control plane when the config names no nodes.
	if len(config.Nodes) == 0 {
		return 1, 0
	}

	workers := 0

	for _, node := range config.Nodes {
		if node.Role == v1alpha4.WorkerRole {
			workers++
		}
	}

	return len(config.Nodes) - workers, workers
}

// nodeCountChange returns the change of field, or none when the counts are equal.
func nodeCountChange(field string, running, configured int) []clusterupdate.Change {
	if running == configured {
		return nil
	}

	return []clusterupdate.Change{{
		Field:    field,
		OldValue: strconv.Itoa(running),
		NewValue: strconv.Itoa(configured),
		Category: clusterupdate.ChangeCategoryRecreateRequired,
		Reason:   "Kind cannot add or remove nodes after creation",
	}}
}

// GetCurrentConfig retrieves the current cluster configuration by probing the
// running cluster via Helm releases, Kubernetes Deployments, and Docker
// containers. Falls back to static defaults when no detector is available. The
// clusterName is used to merge non-introspectable persisted state (e.g.
// vanilla.mirrorsDir) so a configured value does not read as a false
// recreate-required diff on every update.
//
// jscpd:ignore-start
func (k *Provisioner) GetCurrentConfig(
	ctx context.Context,
	clusterName string,
) (*v1alpha1.ClusterSpec, *v1alpha1.ProviderSpec, error) {
	spec := clusterupdate.DefaultCurrentSpec(
		v1alpha1.DistributionVanilla,
		v1alpha1.ProviderDocker,
	)

	if k.componentDetector != nil {
		detected, err := k.componentDetector.DetectComponents(
			ctx,
			v1alpha1.DistributionVanilla,
			v1alpha1.ProviderDocker,
		)
		if err != nil {
			return nil, nil, fmt.Errorf("detect components: %w", err)
		}

		spec = detected
	}

	// jscpd:ignore-end

	err := clusterupdate.MergePersistedState(spec, clusterName)
	if err != nil {
		return nil, nil, fmt.Errorf("merge persisted state: %w", err)
	}

	return spec, nil, nil
}
