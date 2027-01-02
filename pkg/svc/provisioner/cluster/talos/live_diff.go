package talosprovisioner

import (
	"context"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
)

// DiffLiveConfig inspects drift for the read-only cluster diff command. It adds
// live server types without adding replacements to the shared DiffConfig plan.
func (p *Provisioner) DiffLiveConfig(
	ctx context.Context,
	name string,
	oldSpec, newSpec *v1alpha1.ClusterSpec,
) (*clusterupdate.UpdateResult, error) {
	result, err := p.diffConfig(ctx, name, oldSpec, newSpec)
	if err != nil {
		return result, p.maskErr(err)
	}

	err = p.mergeDisruptiveChanges(ctx, name, result, nil)
	if err != nil {
		result.UnknownBaseline = append(result.UnknownBaseline, clusterupdate.Change{
			Field:    talosConfigField,
			OldValue: clusterupdate.UnknownBaselineValue,
			Category: clusterupdate.ChangeCategoryUnknown,
			Reason:   "the live control-plane machine configuration could not be read",
		})
	}

	err = p.mergeServerTypeRollingChanges(ctx, name, result, nil)
	if err != nil {
		result.UnknownBaseline = append(result.UnknownBaseline, clusterupdate.Change{
			Field:    "provider.hetzner.serverTypes",
			OldValue: clusterupdate.UnknownBaselineValue,
			Category: clusterupdate.ChangeCategoryUnknown,
			Reason:   "the live Hetzner server types could not be read",
		})
	}

	return result, nil
}
