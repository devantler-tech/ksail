package diff

import (
	"strings"

	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
)

// clusterFieldPrefix is the prefix used by Engine for ClusterSpec-level fields.
// Provisioner diffs may omit this prefix — normalization strips it before dedup.
const clusterFieldPrefix = "cluster."

// MergeProvisionerDiff merges provisioner-specific diff results into the main diff.
// Provisioner diffs may contain distribution-specific changes (node counts, etc.)
// that the Engine doesn't track. We avoid duplicating fields already covered
// by Engine by checking field names.
func MergeProvisionerDiff(main, provisioner *clusterupdate.UpdateResult) {
	if provisioner == nil {
		return
	}

	refineRollingToRescale(main, provisioner.InPlaceRescale)

	existingFields := collectExistingFields(main)

	main.InPlaceRescale = appendUniqueChanges(
		main.InPlaceRescale, provisioner.InPlaceRescale, existingFields,
	)
	main.InPlaceChanges = appendUniqueChanges(
		main.InPlaceChanges, provisioner.InPlaceChanges, existingFields,
	)
	main.RebootRequired = appendUniqueChanges(
		main.RebootRequired, provisioner.RebootRequired, existingFields,
	)
	main.RecreateRequired = appendUniqueChanges(
		main.RecreateRequired, provisioner.RecreateRequired, existingFields,
	)
	main.RollingRecreate = appendUniqueChanges(
		main.RollingRecreate, provisioner.RollingRecreate, existingFields,
	)
}

// refineRollingToRescale drops the Engine's rolling-recreate entry for every
// field the provisioner classified as an in-place rescale. The Engine only sees
// node counts, so it reports every server-type change on enough nodes as a
// rolling recreate; the provisioner reads the live servers and can prove the
// change keeps each one's disk. Only a rolling recreate is refined: a field the
// Engine put in any other category keeps that category, and the provisioner's
// rescale entry is then dropped as a duplicate.
func refineRollingToRescale(main *clusterupdate.UpdateResult, rescales []clusterupdate.Change) {
	if len(rescales) == 0 {
		return
	}

	refined := make(map[string]bool, len(rescales))
	for _, change := range rescales {
		refined[normalizeFieldName(change.Field)] = true
	}

	kept := make([]clusterupdate.Change, 0, len(main.RollingRecreate))

	for _, change := range main.RollingRecreate {
		if !refined[normalizeFieldName(change.Field)] {
			kept = append(kept, change)
		}
	}

	main.RollingRecreate = kept
}

// normalizeFieldName strips the "cluster." prefix for deduplication purposes,
// so "cluster.vanilla.mirrorsDir" and "vanilla.mirrorsDir" are treated as the same field.
func normalizeFieldName(field string) string {
	return strings.TrimPrefix(field, clusterFieldPrefix)
}

// collectExistingFields builds a set of normalized field names already present in the diff.
func collectExistingFields(d *clusterupdate.UpdateResult) map[string]bool {
	changes := d.AllChanges()
	fields := make(map[string]bool, len(changes))

	for _, c := range changes {
		fields[normalizeFieldName(c.Field)] = true
	}

	return fields
}

// appendUniqueChanges appends changes from src to dst, skipping fields already in existing.
// Field names are normalized before comparison to avoid duplicates caused by prefix differences.
func appendUniqueChanges(
	dst, src []clusterupdate.Change,
	existing map[string]bool,
) []clusterupdate.Change {
	for _, c := range src {
		if !existing[normalizeFieldName(c.Field)] {
			dst = append(dst, c)
		}
	}

	return dst
}
