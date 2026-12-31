package talos

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	talosconfig "github.com/siderolabs/talos/pkg/machinery/config"
	"github.com/siderolabs/talos/pkg/machinery/config/configpatcher"
	"github.com/siderolabs/talos/pkg/machinery/config/generate"
	yamlv3 "gopkg.in/yaml.v3"
	"sigs.k8s.io/yaml"
)

const (
	kubeNodeConfigKind    = "KubeNodeConfig"
	kubeletConfigKind     = "KubeletConfig"
	kubeClusterConfigKind = "KubeClusterConfig"
)

var (
	// ErrLegacyKubeletFieldUnsupported marks a legacy machine.kubelet field that has no Talos 1.14
	// document equivalent. Its message names the fields by key only, never by value.
	ErrLegacyKubeletFieldUnsupported = errors.New(
		"kubelet field has no Talos 1.14 KubeletConfig or KubeNodeConfig equivalent",
	)
	errLegacyAllowSchedulingType = errors.New("expected true or false")
	errLegacyKubeletPinMissing   = errors.New(
		"deleting KubeletConfig requires an explicit kubelet image pin in machine.kubelet.image",
	)
	errLegacyKubeletPinMismatch = errors.New(
		"machine.kubelet.image pin must match the Kubernetes version",
	)
	errLegacyKubeletPinUnreadable = errors.New("cannot read the explicit legacy kubelet image pin")
	errMixedKubeletLayout         = errors.New(
		"cannot combine KubeletConfig with the legacy kubelet layout",
	)
)

const (
	imageField     = "image"
	extraArgsField = "extraArgs"
	deleteDocument = "delete"
)

// legacyNodeFields maps the v1alpha1 machine fields that Talos 1.14 moves into
// the KubeNodeConfig document to their name in that document.
func legacyNodeFields() map[string]string {
	return map[string]string{
		"nodeLabels":      "labels",
		"nodeAnnotations": "annotations",
		"nodeTaints":      "taints",
	}
}

// legacyKubeletNodeFields maps the v1alpha1 machine.kubelet fields that Talos
// 1.14 moves into the KubeNodeConfig document.
func legacyKubeletNodeFields() map[string]string {
	return map[string]string{
		"registerWithFQDN":     "registerWithFQDN",
		"nodeIP":               "nodeIP",
		"skipNodeRegistration": "skipNodeRegistration",
	}
}

// legacyKubeletFields maps the v1alpha1 machine.kubelet fields that Talos 1.14
// moves into the KubeletConfig document.
func legacyKubeletFields() map[string]string {
	return map[string]string{
		imageField:                            imageField,
		"clusterDNS":                          "clusterDNS",
		extraArgsField:                        extraArgsField,
		"extraConfig":                         "config",
		"defaultRuntimeSeccompProfileEnabled": "defaultRuntimeSeccompProfileEnabled",
	}
}

// nodeKubeletMigration is the result of moving legacy node and kubelet fields
// out of a patch set.
type nodeKubeletMigration struct {
	patches []Patch
	// allowSchedulingOnControlPlanes is the value a control-plane node sees, or
	// nil when no cluster or control-plane patch sets it.
	allowSchedulingOnControlPlanes *bool
}

// controlPlaneScheduling resolves allowSchedulingOnControlPlanes the way Talos
// patches a control-plane node: every cluster patch first, then every
// control-plane patch, each in input order. Worker patches never reach a
// control plane, and the setting only taints control planes, so a worker
// patch's value is dropped with the field.
type controlPlaneScheduling struct {
	cluster      *bool
	controlPlane *bool
}

func (s *controlPlaneScheduling) record(scope PatchScope, value *bool) {
	if value == nil {
		return
	}

	switch scope {
	case PatchScopeCluster:
		s.cluster = value
	case PatchScopeControlPlane:
		s.controlPlane = value
	case PatchScopeWorker:
	}
}

func (s *controlPlaneScheduling) resolve() *bool {
	if s.controlPlane != nil {
		return s.controlPlane
	}

	return s.cluster
}

// MigratePatchesToMultiDocument moves the v1alpha1 fields that the Talos 1.14
// documents own out of patches applied outside this manager, such as
// autoscaler pool patches, with the same migrations the manager applies to its
// own patches. Without it, a patch that sets machine.nodeLabels on a 1.14
// config leaves both the legacy field and KubeNodeConfig in place, and Talos
// rejects the result.
//
// A patch's cluster.allowSchedulingOnControlPlanes only decides the generated
// control-plane taint, so it has no effect on a config that is already
// generated and is dropped.
func MigratePatchesToMultiDocument(patches []Patch) ([]Patch, error) {
	return migrateMultiDocumentPatches(patches, false)
}

// MigratePatchesForMultiDocumentConfig keeps additional patches in the
// kubelet layout selected by the already generated node configuration.
func MigratePatchesForMultiDocumentConfig(
	patches []Patch,
	provider talosconfig.Provider,
) ([]Patch, error) {
	if usesLegacyKubelet(provider) {
		return migrateMultiDocumentPatches(patches, true)
	}

	return MigratePatchesToMultiDocument(patches)
}

func usesLegacyKubelet(provider talosconfig.Provider) bool {
	for _, document := range provider.Documents() {
		if document.Kind() == kubeletConfigKind {
			return false
		}
	}

	return true
}

// LegacyKubeletImagePin returns the image explicitly set by an opted-in
// legacy kubelet configuration. The SDK's Image accessor supplies a default
// even when the image is missing, so read the serialized kubelet fields.
func LegacyKubeletImagePin(provider talosconfig.Provider) (string, bool, error) {
	if !usesLegacyKubelet(provider) {
		return "", false, nil
	}

	fields, err := yamlv3.Marshal(provider.K8sKubeletConfig())
	if err != nil {
		return "", true, errLegacyKubeletPinUnreadable
	}

	var pin struct {
		Image string `yaml:"image"`
	}

	err = yamlv3.Unmarshal(fields, &pin)
	if err != nil {
		return "", true, errLegacyKubeletPinUnreadable
	}

	return pin.Image, true, nil
}

func migrateMultiDocumentPatches(patches []Patch, keepLegacyKubelet bool) ([]Patch, error) {
	migrated, err := migrateKubernetesPatchesForContract(patches, talosconfig.TalosVersion1_14)
	if err != nil {
		return nil, fmt.Errorf("migrate Kubernetes patches: %w", err)
	}

	migration, err := migrateNodeAndKubeletPatchesForContract(
		migrated,
		talosconfig.TalosVersion1_14,
		keepLegacyKubelet,
	)
	if err != nil {
		return nil, fmt.Errorf("migrate node and kubelet patches: %w", err)
	}

	return migration.patches, nil
}

// migrateNodeAndKubeletPatchesForContract moves the v1alpha1 node, kubelet and
// cluster-name fields that Talos 1.14 hands to the KubeNodeConfig,
// KubeletConfig and KubeClusterConfig documents. Under that contract Talos
// refuses a config that still sets them in v1alpha1, and drops what it does not refuse (a cluster patch's
// machine.nodeLabels never reaches the node).
//
// cluster.allowSchedulingOnControlPlanes is lifted out of the patches rather
// than translated: in 1.14 it decides whether the generated control-plane
// KubeNodeConfig carries the NoSchedule taint, so it is a generation option.
//
// Earlier contracts keep the v1alpha1 fields, so their patches pass through
// unchanged. The input slice is never modified, so regenerating from the
// stored patches migrates them again.
func migrateNodeAndKubeletPatchesForContract(
	patches []Patch,
	versionContract *talosconfig.VersionContract,
	keepLegacyKubelet bool,
) (nodeKubeletMigration, error) {
	if versionContract == nil || !versionContract.MultidocKubernetesConfigSupported() {
		return nodeKubeletMigration{patches: patches}, nil
	}

	result := nodeKubeletMigration{patches: make([]Patch, 0, len(patches))}

	var scheduling controlPlaneScheduling

	for _, patch := range patches {
		migrated, allowScheduling, err := migrateNodeAndKubeletPatch(patch, keepLegacyKubelet)
		if err != nil {
			return nodeKubeletMigration{}, err
		}

		scheduling.record(patch.Scope, allowScheduling)

		result.patches = append(result.patches, migrated...)
	}

	result.allowSchedulingOnControlPlanes = scheduling.resolve()

	return result, nil
}

// migrateNodeAndKubeletPatch returns the patch, split into the remaining
// legacy content plus one patch per new document so no single patch carries
// two documents of the same kind.
func migrateNodeAndKubeletPatch(patch Patch, keepLegacyKubelet bool) ([]Patch, *bool, error) {
	documents, mapDocuments, err := decodeStrategicMergeDocuments(patch)
	if err != nil {
		return nil, nil, err
	}

	if !mapDocuments {
		return []Patch{patch}, nil, nil
	}

	var (
		allowScheduling *bool
		newDocuments    []map[string]any
		changed         bool
	)

	for _, document := range documents {
		allow, moved, documentChanged, migrateErr := migrateNodeAndKubeletDocument(
			document,
			patch.Path,
			keepLegacyKubelet,
		)
		if migrateErr != nil {
			return nil, nil, migrateErr
		}

		if allow != nil {
			allowScheduling = allow
		}

		newDocuments = append(newDocuments, moved...)
		changed = changed || documentChanged
	}

	if !changed {
		return []Patch{patch}, nil, nil
	}

	migrated, err := splitMigratedNodeKubeletPatch(patch, documents, newDocuments)
	if err != nil {
		return nil, nil, err
	}

	return migrated, allowScheduling, nil
}

func popAllowScheduling(document map[string]any, patchPath string) (bool, bool, error) {
	cluster, found := mapValue(document, "cluster")
	if !found {
		return false, false, nil
	}

	var (
		allow bool
		set   bool
	)

	// allowSchedulingOnMasters is the pre-1.5 spelling of the same setting.
	for _, field := range []string{"allowSchedulingOnMasters", "allowSchedulingOnControlPlanes"} {
		value, present := cluster[field]
		if !present {
			continue
		}

		enabled, isBool := value.(bool)
		if !isBool {
			return false, false, fmt.Errorf(
				"patch %q: cluster.%s: %w",
				patchPath,
				field,
				errLegacyAllowSchedulingType,
			)
		}

		delete(cluster, field)

		allow = enabled
		set = true
	}

	removeEmptyMap(document, "cluster", cluster)

	return allow, set, nil
}

// moveLegacyMachineFields removes the node and kubelet fields from a v1alpha1
// document and returns them as KubeNodeConfig and KubeletConfig documents (nil
// when there is nothing to move).
func moveLegacyMachineFields(
	document map[string]any,
	patchPath string,
	keepLegacyKubelet bool,
) (map[string]any, map[string]any, bool, error) {
	machine, found := mapValue(document, "machine")
	if !found {
		return nil, nil, false, nil
	}

	nodeDocument := map[string]any{}
	kubeletDocument := map[string]any{}

	moveFields(machine, nodeDocument, legacyNodeFields())

	kubelet, hasKubelet := mapValue(machine, "kubelet")
	kubeletFieldsBefore := len(kubelet)

	if hasKubelet {
		moveFields(kubelet, nodeDocument, legacyKubeletNodeFields())

		if !keepLegacyKubelet {
			moveFields(kubelet, kubeletDocument, legacyKubeletFields())

			if len(kubelet) > 0 {
				remaining := slices.Sorted(maps.Keys(kubelet))

				return nil, nil, false, fmt.Errorf(
					"patch %q: machine.kubelet.%s: %w; %s",
					patchPath,
					strings.Join(remaining, ", machine.kubelet."),
					ErrLegacyKubeletFieldUnsupported,
					unsupportedKubeletAdvice(remaining),
				)
			}
		}

		removeEmptyMap(machine, "kubelet", kubelet)
	}

	removeEmptyMap(document, "machine", machine)

	// Removing even an empty object matters when a KubeletConfig is present.
	return withKind(
			nodeDocument,
			kubeNodeConfigKind,
		), withKind(
			kubeletDocument,
			kubeletConfigKind,
		), hasKubelet && (len(kubelet) == 0 || len(kubelet) != kubeletFieldsBefore), nil
}

// unsupportedKubeletAdvice says what to do about the machine.kubelet fields that
// neither KubeletConfig nor KubeNodeConfig takes. It names fields, never values.
func unsupportedKubeletAdvice(fields []string) string {
	const ownDocument = " into its own Talos 1.14 configuration document"

	var advice, others []string

	for _, field := range fields {
		switch field {
		case "credentialProviderConfig":
			advice = append(advice, "move machine.kubelet.credentialProviderConfig "+
				"to KubeCredentialProviderConfig.configuration")
		case "extraMounts":
			advice = append(advice, "machine.kubelet.extraMounts was removed in the Talos 1.14 "+
				"configuration documents; delete it, or keep the mount as described under "+
				`"Retain kubelet mounts on Talos 1.14" in the KSail Talos guide`)
		default:
			others = append(others, "machine.kubelet."+field)
		}
	}

	if len(advice) == 0 {
		return "move it" + ownDocument
	}

	if len(others) > 0 {
		advice = append(advice, "move "+strings.Join(others, ", ")+ownDocument)
	}

	return strings.Join(advice, "; ")
}

func moveFields(source, target map[string]any, fields map[string]string) {
	for legacy, current := range fields {
		value, found := source[legacy]
		if !found {
			continue
		}

		delete(source, legacy)

		target[current] = value
	}
}

func withKind(document map[string]any, kind string) map[string]any {
	if len(document) == 0 {
		return nil
	}

	document[apiVersionField] = multiDocumentAPIVersion
	document[kindField] = kind

	return document
}

func splitMigratedNodeKubeletPatch(
	patch Patch,
	legacyDocuments []map[string]any,
	newDocuments []map[string]any,
) ([]Patch, error) {
	// Re-encoding through a map sorts keys, and Talos selects a list entry by
	// its first non-$patch key, so a multi-key deletion could change target.
	for _, document := range legacyDocuments {
		if ambiguousListDeletion(document) {
			return nil, fmt.Errorf("migrate patch %q: %w", patch.Path, errMigrationDeletion)
		}
	}

	migrated := make([]Patch, 0, len(newDocuments))

	remaining, err := marshalNonEmptyDocuments(legacyDocuments)
	if err != nil {
		return nil, fmt.Errorf("marshal migrated patch %q: %w", patch.Path, err)
	}

	if len(remaining) > 0 {
		legacy := patch

		legacy.Content = append(bytes.Join(remaining, []byte("\n---\n")), '\n')
		migrated = append(migrated, legacy)
	}

	for _, document := range newDocuments {
		encoded, err := yaml.Marshal(document)
		if err != nil {
			return nil, fmt.Errorf("marshal migrated patch %q: %w", patch.Path, err)
		}

		moved := patch
		moved.Content = encoded
		migrated = append(migrated, moved)
	}

	return migrated, nil
}

// moveLegacyClusterName moves cluster.clusterName into a KubeClusterConfig
// document, which owns the name under the 1.14 contract.
func moveLegacyClusterName(document map[string]any) map[string]any {
	cluster, found := mapValue(document, "cluster")
	if !found {
		return nil
	}

	clusterDocument := map[string]any{}
	moveFields(cluster, clusterDocument, map[string]string{"clusterName": "clusterName"})
	removeEmptyMap(document, "cluster", cluster)

	return withKind(clusterDocument, kubeClusterConfigKind)
}

// migrateNodeAndKubeletDocument migrates one v1alpha1 document in place. It
// returns the allowSchedulingOnControlPlanes value it lifted (nil when absent),
// the new documents, and whether the document changed.
func migrateNodeAndKubeletDocument(
	document map[string]any,
	patchPath string,
	keepLegacyKubelet bool,
) (*bool, []map[string]any, bool, error) {
	if kind, multiDocument := document[kindField]; multiDocument {
		if keepLegacyKubelet && kind == kubeletConfigKind && !deletesKubeletDocument(document) {
			return nil, nil, false, fmt.Errorf("patch %q: %w", patchPath, errMixedKubeletLayout)
		}

		return nil, nil, false, nil
	}

	var allowScheduling *bool

	allow, found, err := popAllowScheduling(document, patchPath)
	if err != nil {
		return nil, nil, false, err
	}

	if found {
		allowScheduling = &allow
	}

	nodeDocument, kubeletDocument, kubeletRemoved, err := moveLegacyMachineFields(
		document,
		patchPath,
		keepLegacyKubelet,
	)
	if err != nil {
		return nil, nil, false, err
	}

	moved := slices.DeleteFunc([]map[string]any{
		moveLegacyClusterName(document), nodeDocument, kubeletDocument,
	}, func(candidate map[string]any) bool {
		return candidate == nil
	})

	return allowScheduling, moved, found || kubeletRemoved || len(moved) > 0, nil
}

// genOptions returns the generation options the migration lifted out of the
// patches.
func (m nodeKubeletMigration) genOptions() []generate.Option {
	if m.allowSchedulingOnControlPlanes == nil {
		return nil
	}

	return []generate.Option{
		generate.WithAllowSchedulingOnControlPlanes(*m.allowSchedulingOnControlPlanes),
	}
}

type legacyKubeletRoles struct {
	controlPlane bool
	worker       bool
}

func selectLegacyKubeletRoles(
	patches []Patch,
	versionContract *talosconfig.VersionContract,
) (legacyKubeletRoles, error) {
	var roles legacyKubeletRoles

	if versionContract == nil || !versionContract.MultidocKubernetesConfigSupported() {
		return roles, nil
	}

	for _, patch := range patches {
		documents, _, err := decodeStrategicMergeDocuments(patch)
		if err != nil {
			return roles, err
		}

		if slices.ContainsFunc(documents, deletesKubeletDocument) {
			roles.controlPlane = roles.controlPlane || patch.Scope == PatchScopeCluster ||
				patch.Scope == PatchScopeControlPlane
			roles.worker = roles.worker || patch.Scope == PatchScopeCluster ||
				patch.Scope == PatchScopeWorker
		}
	}

	return roles, nil
}

func deletesKubeletDocument(document map[string]any) bool {
	return document[kindField] == kubeletConfigKind &&
		document[apiVersionField] == multiDocumentAPIVersion &&
		document["$patch"] == deleteDocument
}

// scopedPatches are a contract's migrated patches split by scope, with the
// options lifted into generation and the kubelet layout selected per role.
type scopedPatches struct {
	cluster       []configpatcher.Patch
	controlPlane  []configpatcher.Patch
	worker        []configpatcher.Patch
	genOptions    []generate.Option
	legacyKubelet legacyKubeletRoles
}

// scopePatchesForContract migrates the node and kubelet fields for the
// contract and splits the result by scope.
func scopePatchesForContract(
	patches []Patch,
	versionContract *talosconfig.VersionContract,
) (scopedPatches, error) {
	roles, err := selectLegacyKubeletRoles(patches, versionContract)
	if err != nil {
		return scopedPatches{}, err
	}

	if roles.controlPlane == roles.worker {
		scoped, err := migrateScopedPatches(patches, versionContract, roles.worker)
		scoped.legacyKubelet = roles

		return scoped, err
	}

	// Shared settings must be migrated for the layout of each role when
	// only one role deletes KubeletConfig. Apply shared patches before its
	// role-specific patches, as the Talos bundle normally does.
	controlPlane, err := migrateScopedPatches(
		patchesForRole(patches, PatchScopeControlPlane), versionContract, roles.controlPlane,
	)
	if err != nil {
		return scopedPatches{}, err
	}

	worker, err := migrateScopedPatches(
		patchesForRole(patches, PatchScopeWorker), versionContract, roles.worker,
	)
	if err != nil {
		return scopedPatches{}, err
	}

	return scopedPatches{
		controlPlane:  append(controlPlane.cluster, controlPlane.controlPlane...),
		worker:        append(worker.cluster, worker.worker...),
		genOptions:    controlPlane.genOptions,
		legacyKubelet: roles,
	}, nil
}

func patchesForRole(patches []Patch, role PatchScope) []Patch {
	return slices.DeleteFunc(slices.Clone(patches), func(patch Patch) bool {
		return patch.Scope != PatchScopeCluster && patch.Scope != role
	})
}

func migrateScopedPatches(
	patches []Patch,
	versionContract *talosconfig.VersionContract,
	keepLegacyKubelet bool,
) (scopedPatches, error) {
	migration, err := migrateNodeAndKubeletPatchesForContract(
		patches,
		versionContract,
		keepLegacyKubelet,
	)
	if err != nil {
		return scopedPatches{}, fmt.Errorf("failed to migrate node and kubelet patches: %w", err)
	}

	patches, err = migrateEtcdPatchesForContract(migration.patches, versionContract)
	if err != nil {
		return scopedPatches{}, fmt.Errorf("failed to migrate etcd patches: %w", err)
	}

	cluster, controlPlane, worker, err := categorizePatchesByScope(patches)
	if err != nil {
		return scopedPatches{}, err
	}

	return scopedPatches{
		cluster:      cluster,
		controlPlane: controlPlane,
		worker:       worker,
		genOptions:   migration.genOptions(),
	}, nil
}
