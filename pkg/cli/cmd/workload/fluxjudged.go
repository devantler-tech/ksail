package workload

import (
	"path/filepath"
	"strings"

	"github.com/devantler-tech/ksail/v7/pkg/fsutil"
	kustomizev1 "github.com/fluxcd/kustomize-controller/api/v1"
)

// judgedComposed reports whether dir is judged by its composed output alone.
func (v *kustomizationValidator) judgedComposed(dir string) bool {
	_, judged := v.composedOnly[dir]

	return judged
}

// findComposedOnly returns the folders whose own output is certainly never
// applied, so only their composed output is judged. Leaving out a check is safe
// only when every way the tree applies the folder is known. Any diagnostic from
// planning (a binding that is ambiguous, cannot be reproduced or cannot be read)
// therefore keeps every folder's own checks, and so does a Flux Kustomization
// nothing renders whose path reaches the folder.
func (v *kustomizationValidator) findComposedOnly(bindingErr error) map[string]struct{} {
	folders := map[string]struct{}{}

	if bindingErr != nil {
		return folders
	}

	var paths []string

	for dir, binding := range v.plan.bindings {
		if !v.plan.appliedOnlyComposed(dir) || binding.suspended() {
			continue
		}

		if paths == nil {
			paths = v.unrenderedFluxPaths()
		}

		if !v.reached(dir, paths) {
			folders[dir] = struct{}{}
		}
	}

	return folders
}

// suspended reports whether Flux currently applies nothing through the binding.
func (b *fluxBinding) suspended() bool {
	spec, _ := b.object["spec"].(map[string]any)
	suspended, _ := spec["suspend"].(bool)

	return suspended
}

// unrenderedFluxPaths are the spec.path values of the Flux Kustomizations from the
// tree's own source that no folder renders: another cluster's entry, applied by
// hand or by a tool validation does not see.
func (v *kustomizationValidator) unrenderedFluxPaths() []string {
	paths := []string{}
	listed := v.listedResources()

	for _, file := range v.looseFiles {
		if _, found := listed[file]; found || v.inGeneratedFolder(file) {
			continue
		}

		data, err := fsutil.ReadFileSafe(v.dirPath, file)
		if err != nil {
			continue
		}

		for _, doc := range decodeDocuments(data) {
			path, found := ownSourcePath(doc)
			if found {
				paths = append(paths, path)
			}
		}
	}

	return paths
}

// ownSourcePath returns the spec.path of doc when it is a Flux Kustomization that
// names the tree's own source. The fields are read without decoding the object, and
// without its namespace: one that does not decode, or whose namespace is set
// elsewhere, still says which folder it applies.
func ownSourcePath(doc map[string]any) (string, bool) {
	apiVersion, _ := doc["apiVersion"].(string)
	if doc["kind"] != kustomizev1.KustomizationKind ||
		!strings.HasPrefix(apiVersion, fluxKustomizeGroup+"/") {
		return "", false
	}

	spec, _ := doc["spec"].(map[string]any)
	source, _ := spec["sourceRef"].(map[string]any)
	path, _ := spec["path"].(string)

	return path, source["name"] == fluxSystemSource
}

// listedResources are the files some kustomization in the tree lists as a resource,
// and so renders.
func (v *kustomizationValidator) listedResources() map[string]struct{} {
	listed := map[string]struct{}{}

	for _, dir := range v.kustomizations {
		kust, ok := readKustomization(v.dirPath, dir)
		if !ok {
			continue
		}

		for _, resource := range kust.Resources {
			listed[filepath.Join(dir, resource)] = struct{}{}
		}
	}

	return listed
}

// inGeneratedFolder reports whether Flux generates the kustomization that renders file.
func (v *kustomizationValidator) inGeneratedFolder(file string) bool {
	for _, dir := range v.plan.generatedTargets() {
		if within(dir, file) {
			return true
		}
	}

	return false
}

// reached reports whether one of paths names dir, or a folder above it that has no
// kustomization file, for which Flux generates one that includes dir. A path that
// still holds a variable may name any folder.
func (v *kustomizationValidator) reached(dir string, paths []string) bool {
	for _, path := range paths {
		if strings.Contains(path, "${") {
			return true
		}

		for _, root := range []string{v.sourceRoots.git, v.sourceRoots.artifact} {
			target := filepath.Join(root, filepath.FromSlash(path))

			canonical, err := fsutil.EvalCanonicalPath(target)
			if err == nil {
				target = canonical
			}

			_, hasFile := readKustomization(v.dirPath, target)
			if target == dir || (!hasFile && within(target, dir)) {
				return true
			}
		}
	}

	return false
}

// within reports whether path is inside dir.
func within(dir, path string) bool {
	rel, err := filepath.Rel(dir, path)

	return err == nil && filepath.IsLocal(rel)
}
