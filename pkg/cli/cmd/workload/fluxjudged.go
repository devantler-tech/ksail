package workload

import (
	"context"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	"github.com/devantler-tech/ksail/v7/pkg/fsutil"
	kustomizev1 "github.com/fluxcd/kustomize-controller/api/v1"
)

// fluxInstanceKind applies a folder of the tree itself, through spec.sync.path.
const fluxInstanceKind = "FluxInstance"

// fluxApplication is one document in the tree that may apply a folder of it.
type fluxApplication struct {
	path        string
	targets     []string
	composition map[string]any
	suspended   bool
}

// judgedComposed reports whether dir is judged by its composed output alone.
func (v *kustomizationValidator) judgedComposed(dir string) bool {
	_, judged := v.composedOnly[dir]

	return judged
}

// findComposedOnly returns the folders whose own output is certainly never
// applied, so only their composed output is judged. Leaving out a check is safe
// only when every way the tree applies the folder is known, so nothing here tries
// to tell which documents the cluster receives: every Flux Kustomization in any
// file in any folder's output and in any composed output counts, and one that
// reaches the folder and would not compose it as its binding does keeps the
// folder's own checks. Any planning diagnostic (a binding that is ambiguous,
// cannot be reproduced or cannot be read) keeps every folder's.
func (v *kustomizationValidator) findComposedOnly(
	ctx context.Context,
	bindingErr error,
) map[string]struct{} {
	folders := map[string]struct{}{}

	if bindingErr != nil {
		return folders
	}

	for dir := range v.plan.bindings {
		if v.plan.appliedOnlyComposed(dir) {
			folders[dir] = struct{}{}
		}
	}

	if len(folders) == 0 {
		return folders
	}

	applications, err := v.fluxApplications(ctx)
	if err != nil {
		return map[string]struct{}{}
	}

	if slices.ContainsFunc(applications, v.opaque) {
		return map[string]struct{}{}
	}

	for dir := range folders {
		for _, application := range applications {
			if v.appliedOtherwise(dir, application) {
				delete(folders, dir)

				break
			}
		}
	}

	return folders
}

// fluxApplications collects every document that may apply a folder of the tree,
// from its files, from what its folders render and from what Flux composes. What a
// parent that planning does not know would compose is not here: it is opaque.
func (v *kustomizationValidator) fluxApplications(
	ctx context.Context,
) ([]fluxApplication, error) {
	var applications []fluxApplication

	files, err := findYAMLFiles(v.dirPath)
	if err != nil {
		return nil, err
	}

	for _, file := range files {
		data, err := fsutil.ReadFileSafe(v.dirPath, file)
		if err != nil {
			return nil, err //nolint:wrapcheck // only decides that no check is left out
		}

		applications = appendApplications(applications, data)
	}

	for _, manifests := range v.built {
		applications = appendApplications(applications, manifests.data)
	}

	for dir, binding := range v.plan.bindings {
		if !binding.composed() {
			continue
		}

		data, _, err := binding.render(dir, v.composer(ctx))
		if err != nil {
			return nil, err
		}

		applications = appendApplications(applications, data)
	}

	for index := range applications {
		applications[index].targets = v.targets(applications[index].path)
	}

	return applications, nil
}

func appendApplications(applications []fluxApplication, data []byte) []fluxApplication {
	for _, doc := range decodeDocuments(data) {
		applications = collectApplications(applications, doc)
	}

	return applications
}

// collectApplications appends the applications in value, however deep another
// object, such as a List or a ResourceSet, embeds them. The fields are read without
// decoding the object, so one that does not decode still counts.
func collectApplications(applications []fluxApplication, value any) []fluxApplication {
	switch node := value.(type) {
	case []any:
		for _, item := range node {
			applications = collectApplications(applications, item)
		}
	case map[string]any:
		if application, found := applicationOf(node); found {
			return append(applications, application)
		}

		for _, item := range node {
			applications = collectApplications(applications, item)
		}
	}

	return applications
}

// applicationOf reads object as a Flux Kustomization or a FluxInstance that applies
// a folder from the tree's own source. The source's namespace is not compared, since
// something else may set it, and a name that still holds a variable may be any source.
func applicationOf(object map[string]any) (fluxApplication, bool) {
	spec, _ := object["spec"].(map[string]any)

	if object["kind"] == fluxInstanceKind {
		sync, _ := spec["sync"].(map[string]any)
		path, found := sync["path"].(string)

		return fluxApplication{path: path}, found
	}

	apiVersion, _ := object["apiVersion"].(string)
	source, _ := spec["sourceRef"].(map[string]any)
	name, _ := source["name"].(string)

	if object["kind"] != kustomizev1.KustomizationKind ||
		!strings.HasPrefix(apiVersion, fluxKustomizeGroup+"/") ||
		(name != fluxSystemSource && !strings.Contains(name, "${")) {
		return fluxApplication{}, false
	}

	path, _ := spec["path"].(string)

	// An absent suspend means applied. Any value but false, which a variable could
	// hold, counts as not applied, so the composition cannot be relied on.
	suspend, set := spec["suspend"]

	return fluxApplication{
		path:        path,
		composition: fluxComposition(object),
		suspended:   set && suspend != false,
	}, true
}

// appliedOtherwise reports whether application reaches dir and the cluster may
// receive dir through it in another form than its binding composes: a path below
// dir applies part of it, one above it that has no kustomization file generates one
// that includes dir, and one that still holds a variable may name any folder.
func (v *kustomizationValidator) appliedOtherwise(dir string, application fluxApplication) bool {
	same := !application.suspended &&
		reflect.DeepEqual(application.composition, v.plan.bindings[dir].composition)

	if strings.Contains(application.path, "${") {
		return true
	}

	for _, target := range application.targets {
		switch {
		case target == dir:
			if !same {
				return true
			}
		case within(dir, target):
			return true
		case within(target, dir):
			_, hasFile := readKustomization(v.dirPath, target)
			if !hasFile {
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

// targets are the folders path names under each source root.
func (v *kustomizationValidator) targets(path string) []string {
	roots := []string{v.sourceRoots.git, v.sourceRoots.artifact}
	targets := make([]string, 0, len(roots))

	for _, root := range roots {
		target := filepath.Join(root, filepath.FromSlash(path))

		canonical, err := fsutil.EvalCanonicalPath(target)
		if err == nil {
			target = canonical
		}

		targets = append(targets, target)
	}

	return targets
}

// opaque reports whether application can rewrite or add the Flux Kustomizations its
// folder renders without planning having composed it, so what those apply is unknown.
func (v *kustomizationValidator) opaque(application fluxApplication) bool {
	rewrites := slices.ContainsFunc(
		[]string{"patches", "patchesStrategicMerge", "patchesJson6902", "components"},
		func(field string) bool { return application.composition[field] != nil },
	)

	return rewrites && !slices.ContainsFunc(application.targets, func(dir string) bool {
		binding, bound := v.plan.bindings[dir]

		return bound && reflect.DeepEqual(binding.composition, application.composition)
	})
}
