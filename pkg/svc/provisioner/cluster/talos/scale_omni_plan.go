package talosprovisioner

import (
	"cmp"
	"context"
	"fmt"
	"strings"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	omniprovider "github.com/devantler-tech/ksail/v7/pkg/svc/provider/omni"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
)

// omniPatchField starts the name of a changed config patch in the plan.
const omniPatchField = "omni.patches."

// appendOmniScalingChanges adds what a new number of nodes also sends to Omni: the config patches
// that differ from the cluster's. Without a new number of nodes nothing is sent, so nothing is
// added. An error ends the update before it sends anything.
func (p *Provisioner) appendOmniScalingChanges(
	ctx context.Context,
	name string,
	oldSpec, newSpec *v1alpha1.ClusterSpec,
	result *clusterupdate.UpdateResult,
) error {
	if p.omniOpts == nil ||
		(oldSpec.ControlPlanes == newSpec.ControlPlanes && oldSpec.Workers == newSpec.Workers) {
		return nil
	}

	omniProv, err := p.omniProvider()
	if err != nil {
		return err
	}

	clusterName := p.resolveClusterName(name)

	talosVersion, kubernetesVersion, err := omniProv.ClusterVersions(ctx, clusterName)
	if err != nil {
		return fmt.Errorf("plan the change of nodes in Omni: %w", err)
	}

	p.sayWhichOmniVersionsStay(talosVersion, kubernetesVersion)

	template, err := omniprovider.BuildClusterTemplate(omniprovider.TemplateParams{
		ClusterName:       clusterName,
		TalosVersion:      talosVersion,
		KubernetesVersion: kubernetesVersion,
		ControlPlanes:     int(newSpec.ControlPlanes),
		Workers:           int(newSpec.Workers),
		// How machines are picked changes no config patch, and picking them needs free ones.
		MachineClass: cmp.Or(p.omniMachineClass(), "plan"),
		Patches:      p.buildOmniPatchInfos(),
	})
	if err != nil {
		return fmt.Errorf("plan the change of nodes in Omni: %w", err)
	}

	changes, err := omniProv.PatchChanges(ctx, template)
	if err != nil {
		return fmt.Errorf("plan the change of nodes in Omni: %w", err)
	}

	for _, change := range changes {
		result.InPlaceChanges = append(result.InPlaceChanges, omniPatchChange(change))
	}

	return nil
}

// omniPatchChange names a config patch in the plan, without its content.
func omniPatchChange(change omniprovider.PatchChange) clusterupdate.Change {
	before, after := "current", "changed"

	switch {
	case !change.Before:
		before, after = "absent", "added"
	case !change.After:
		after = "removed"
	}

	return clusterupdate.Change{
		Field:    omniPatchField + change.Scope + "/" + change.Name,
		OldValue: before,
		NewValue: after,
		Category: clusterupdate.ChangeCategoryInPlace,
		Reason:   "sent to Omni together with the new number of nodes",
	}
}

// sayWhichOmniVersionsStay tells the user that a version in ksail.yaml is not sent.
func (p *Provisioner) sayWhichOmniVersionsStay(talosVersion, kubernetesVersion string) {
	pinnedTalos, pinnedKubernetes := p.pinnedOmniVersions()

	for _, version := range []struct{ product, running, pinned string }{
		{"Talos", talosVersion, pinnedTalos},
		{"Kubernetes", kubernetesVersion, pinnedKubernetes},
	} {
		if version.pinned == "" || strings.TrimPrefix(version.pinned, "v") == version.running {
			continue
		}

		_, _ = fmt.Fprintf(p.logWriter,
			"  ⚠ The cluster keeps %s %s, not %s from ksail.yaml: start an upgrade in Omni\n",
			version.product, version.running, version.pinned)
	}
}
