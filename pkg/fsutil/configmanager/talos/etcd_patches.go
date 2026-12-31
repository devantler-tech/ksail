package talos

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	talosconfig "github.com/siderolabs/talos/pkg/machinery/config"
)

const etcdMemberConfigKind = "EtcdMemberConfig"

// ErrLegacyEtcdFieldUnsupported marks a legacy cluster.etcd field that KSail cannot move into the
// Talos 1.15 EtcdMemberConfig document. Its message names the fields by key only, never by value.
var ErrLegacyEtcdFieldUnsupported = errors.New(
	"etcd field has no Talos 1.15 EtcdMemberConfig equivalent",
)

// ErrEtcdPatchForWorkers marks a cluster.etcd patch for workers. Only control planes run etcd.
var ErrEtcdPatchForWorkers = errors.New(
	"cluster.etcd only applies to control planes; move it to the control-plane patches",
)

// legacyEtcdFields maps the v1alpha1 cluster.etcd fields that Talos 1.15 moves into the
// EtcdMemberConfig document to their name in that document.
func legacyEtcdFields() map[string]string {
	return map[string]string{
		imageField:          imageField,
		extraArgsField:      extraArgsField,
		"advertisedSubnets": "advertisedSubnets",
		"listenSubnets":     "listenSubnets",
	}
}

// migrateEtcdPatchesForContract moves cluster.etcd out of v1alpha1 patches for the contracts whose
// generated configuration holds etcd in its own documents. Talos refuses a configuration that has
// both. The new document is only valid on control planes, so a cluster-scoped patch moves there. A
// worker patch with etcd settings is an error, as Talos never accepted them on workers.
func migrateEtcdPatchesForContract(
	patches []Patch,
	versionContract *talosconfig.VersionContract,
) ([]Patch, error) {
	if versionContract == nil || !versionContract.EtcdMultidocConfig() {
		return patches, nil
	}

	migrated := make([]Patch, 0, len(patches))

	for _, patch := range patches {
		split, err := migrateEtcdPatch(patch)
		if err != nil {
			return nil, err
		}

		migrated = append(migrated, split...)
	}

	return migrated, nil
}

func migrateEtcdPatch(patch Patch) ([]Patch, error) {
	documents, mapDocuments, err := decodeStrategicMergeDocuments(patch)
	if err != nil {
		return nil, err
	}

	if !mapDocuments {
		return []Patch{patch}, nil
	}

	members, changed, err := moveLegacyEtcdDocuments(documents, patch.Path)
	if err != nil {
		return nil, err
	}

	if !changed {
		return []Patch{patch}, nil
	}

	remaining, err := splitMigratedNodeKubeletPatch(patch, documents, nil)
	if err != nil {
		return nil, err
	}

	if patch.Scope == PatchScopeWorker && len(members) > 0 {
		return nil, fmt.Errorf("patch %q: %w", patch.Path, ErrEtcdPatchForWorkers)
	}

	controlPlanePatch := patch
	controlPlanePatch.Scope = PatchScopeControlPlane

	moved, err := splitMigratedNodeKubeletPatch(controlPlanePatch, nil, members)
	if err != nil {
		return nil, err
	}

	return append(remaining, moved...), nil
}

// moveLegacyEtcdDocuments moves cluster.etcd out of every document and reports whether any had it.
func moveLegacyEtcdDocuments(
	documents []map[string]any,
	patchPath string,
) ([]map[string]any, bool, error) {
	var (
		members []map[string]any
		changed bool
	)

	for _, document := range documents {
		member, found, err := moveLegacyEtcd(document, patchPath)
		if err != nil {
			return nil, false, err
		}

		changed = changed || found

		if member != nil {
			members = append(members, member)
		}
	}

	return members, changed, nil
}

// moveLegacyEtcd removes cluster.etcd from a v1alpha1 document and returns it as an
// EtcdMemberConfig document, or nil when the section was empty.
func moveLegacyEtcd(document map[string]any, patchPath string) (map[string]any, bool, error) {
	if _, multiDocument := document[kindField]; multiDocument {
		return nil, false, nil
	}

	cluster, found := mapValue(document, "cluster")
	if !found {
		return nil, false, nil
	}

	etcd, found := mapValue(cluster, "etcd")
	if !found {
		return nil, false, nil
	}

	member := map[string]any{}
	moveFields(etcd, member, legacyEtcdFields())

	if len(etcd) > 0 {
		return nil, false, fmt.Errorf(
			"patch %q: cluster.etcd.%s: %w; move it into its own Talos 1.15 configuration document",
			patchPath,
			strings.Join(slices.Sorted(maps.Keys(etcd)), ", cluster.etcd."),
			ErrLegacyEtcdFieldUnsupported,
		)
	}

	removeEmptyMap(cluster, "etcd", etcd)
	removeEmptyMap(document, "cluster", cluster)

	return withKind(member, etcdMemberConfigKind), true, nil
}
