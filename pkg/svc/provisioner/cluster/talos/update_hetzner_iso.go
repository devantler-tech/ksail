package talosprovisioner

import (
	"context"
	"errors"
	"fmt"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provider/hetzner"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clustererr"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	"github.com/devantler-tech/ksail/v7/pkg/svc/versionresolver"
)

var errHetznerDefaultISOTooOld = errors.New(
	"default Hetzner ISO is older than the Talos version needed for new nodes",
)

// updateAddsTalosNodes covers scale-up and rolling replacement, the two update
// paths that need to boot new machines.
func updateAddsTalosNodes(
	oldSpec, newSpec *v1alpha1.ClusterSpec,
	result *clusterupdate.UpdateResult,
) bool {
	return (result != nil && result.HasRollingRecreate()) || (oldSpec != nil && newSpec != nil &&
		(newSpec.ControlPlanes > oldSpec.ControlPlanes || newSpec.Workers > oldSpec.Workers))
}

// checkHetznerUpdateISO verifies the version of the tracked default ISO before
// any update steps can change servers. Custom ISOs use the operator's version
// declaration. Prepared and managed snapshots are validated by their own paths.
func (p *Provisioner) checkHetznerUpdateISO(ctx context.Context, clusterName string) error {
	if !p.newNodesBootDefaultHetznerISO(ctx) {
		return nil
	}

	if version := p.PinnedDistributionVersion(); version != "" {
		err := validateDefaultHetznerISOVersion(version)
		if err != nil {
			return err
		}
	}

	return p.checkRunningTalosAgainstDefaultISO(ctx, clusterName)
}

// newNodesBootDefaultHetznerISO reports whether new servers start from the tracked default ISO
// rather than from a snapshot or an ISO the operator chose.
func (p *Provisioner) newNodesBootDefaultHetznerISO(ctx context.Context) bool {
	if p.hetznerOpts == nil || p.talosOpts == nil || p.talosOpts.ISO != v1alpha1.DefaultTalosISO {
		return false
	}

	_, prepared := hetzner.BootstrapResourcesFromContext(ctx)

	return !prepared && p.hetznerSnapshotSchematic() == ""
}

// checkRunningTalosAgainstDefaultISO refuses the default ISO when a running node is newer than it.
func (p *Provisioner) checkRunningTalosAgainstDefaultISO(
	ctx context.Context,
	clusterName string,
) error {
	nodes, err := p.getNodesByRole(ctx, clusterName)
	if err != nil {
		return fmt.Errorf("list running nodes to verify the default Hetzner ISO: %w", err)
	}

	if len(nodes) == 0 {
		return fmt.Errorf(
			"verify the default Hetzner ISO against running nodes: %w",
			clustererr.ErrNoNodesFound,
		)
	}

	for _, node := range nodes {
		version, versionErr := p.getRunningTalosVersion(ctx, node.IP)
		if versionErr != nil {
			return fmt.Errorf(
				"read running Talos version to verify the default Hetzner ISO: %w",
				versionErr,
			)
		}

		err := validateDefaultHetznerISOVersion(version)
		if err != nil {
			return err
		}
	}

	return nil
}

func validateDefaultHetznerISOVersion(target string) error {
	isoVersion, err := versionresolver.ParseVersion(v1alpha1.DefaultHetznerTalosVersion)
	if err != nil {
		return fmt.Errorf("parse the default Hetzner Talos ISO version: %w", err)
	}

	targetVersion, err := versionresolver.ParseVersion(target)
	if err != nil {
		return fmt.Errorf("compare Talos version %q with the default Hetzner ISO: %w", target, err)
	}

	if isoVersion.Less(targetVersion) {
		return fmt.Errorf(
			"%w: ISO boots %s, cluster requires %s; configure a Talos snapshot or a matching custom ISO",
			errHetznerDefaultISOTooOld,
			v1alpha1.DefaultHetznerTalosVersion,
			target,
		)
	}

	return nil
}
