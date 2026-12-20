package workload

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/fsutil"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

var (
	errFluxCoverageConfig = errors.New(
		"--require-flux-workloads needs a KSail configuration with the Flux GitOps engine",
	)
	errFluxOverlayOutside = errors.New(
		"configured Flux overlay must be inside the source and validation roots",
	)
	errFluxOverlayNotKustomization = errors.New("missing kustomization file")
	errNoFluxWorkloadImages        = errors.New("no reachable workload images")
)

type fluxWorkloadCoverage struct {
	dir  string
	path string
}

func resolveFluxWorkloadCoverage(
	cfg *v1alpha1.Cluster, found bool, loadErr error, validationRoot string,
) (*fluxWorkloadCoverage, error) {
	if !found || cfg == nil || loadErr != nil ||
		cfg.Spec.Cluster.GitOpsEngine != v1alpha1.GitOpsEngineFlux {
		return nil, errors.Join(errFluxCoverageConfig, loadErr)
	}

	path := filepath.Clean(filepath.FromSlash(cfg.Spec.Workload.KustomizationFile))

	dir, err := resolveFluxOverlayDir(resolveSourceDir(cfg, ""), validationRoot, path)
	if err != nil {
		return nil, err
	}

	if !hasKustomizationFile(dir) {
		return nil, fmt.Errorf(
			"configured Flux overlay %q: %w",
			path,
			errFluxOverlayNotKustomization,
		)
	}

	return &fluxWorkloadCoverage{dir: dir, path: path}, nil
}

func resolveFluxOverlayDir(sourceDir, validationRoot, path string) (string, error) {
	if !filepath.IsLocal(path) {
		return "", fmt.Errorf("%w: %q", errFluxOverlayOutside, path)
	}

	source, err := fsutil.EvalCanonicalPath(sourceDir)
	if err != nil {
		return "", fmt.Errorf("resolve Flux overlay source: %w", err)
	}

	dir, err := filepath.EvalSymlinks(filepath.Join(source, path))
	if errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("configured Flux overlay %q does not exist: %w", path, err)
	}

	if err != nil {
		return "", fmt.Errorf("resolve Flux overlay %q: %w", path, err)
	}

	for _, root := range []string{source, validationRoot} {
		rel, err := filepath.Rel(root, dir)
		if err != nil || !filepath.IsLocal(rel) {
			return "", fmt.Errorf("%w: %q", errFluxOverlayOutside, path)
		}
	}

	return dir, nil
}

func (c *fluxWorkloadCoverage) noImages() error {
	return fmt.Errorf("configured Flux overlay %q has %w", c.path, errNoFluxWorkloadImages)
}

// Walk only the source-owned, running Flux bindings reachable from the selected
// overlay. Every counted workload comes from output the normal validation passed.
func (v *kustomizationValidator) checkFluxWorkloadCoverage(ctx context.Context) error {
	coverage := v.coverage
	if coverage == nil {
		return nil
	}

	var skipKinds []string
	if v.opts != nil {
		skipKinds = v.opts.SkipKinds
	}

	pending := []string{coverage.dir}
	seen := map[string]bool{coverage.dir: true}

	for i := 0; i < len(pending); i++ {
		dir := pending[i]

		data, err := v.fluxCoverageOutput(ctx, dir)
		if err != nil {
			return err
		}

		for _, doc := range decodeDocuments(data) {
			if hasWorkloadImage(doc, skipKinds) {
				return nil
			}

			target, err := v.fluxCoverageTarget(doc)
			if err != nil {
				return err
			}

			if target != "" && !seen[target] {
				seen[target] = true
				pending = append(pending, target)
			}
		}
	}

	return coverage.noImages()
}

func (v *kustomizationValidator) fluxCoverageOutput(
	ctx context.Context,
	dir string,
) ([]byte, error) {
	if dir == v.coverage.dir {
		return v.built[dir].data, nil
	}

	if binding, bound := v.plan.bindings[dir]; bound && binding.composed() {
		data, _, err := binding.render(dir, v.composer(ctx))

		return data, err
	}

	return v.built[dir].data, nil
}

func (v *kustomizationValidator) fluxCoverageTarget(doc map[string]any) (string, error) {
	kustomization, ok, err := decodeFluxKustomization(doc)
	if err != nil {
		return "", err
	}

	if !ok || !fromOwnSource(kustomization) || kustomization.Spec.Suspend {
		return "", nil
	}

	owner := kustomization.Namespace + "/" + kustomization.Name

	dir, _, err := resolveBindingDir(v.dirPath, v.sourceRoots, kustomization, owner)
	if err != nil {
		return "", err
	}

	_, bound := v.plan.bindings[dir]
	_, passed := v.passed[dir]

	if !bound || !passed {
		return "", nil
	}

	return dir, nil
}

// hasWorkloadImage recognises the Kubernetes pod-spec paths, including init
// and ephemeral containers, once the manifests have passed normal validation.
func hasWorkloadImage(doc map[string]any, skipKinds []string) bool {
	const (
		specField = "spec"
		appsGroup = "apps"
	)

	object := unstructured.Unstructured{Object: doc}
	gvk := object.GroupVersionKind()

	// Validation expands Kubernetes Lists before applying exclusions to their items.
	if gvk == (schema.GroupVersionKind{Version: "v1", Kind: "List"}) {
		items, _ := doc["items"].([]any)

		return slices.ContainsFunc(items, func(item any) bool {
			child, ok := item.(map[string]any)

			return ok && hasWorkloadImage(child, skipKinds)
		})
	}

	if slices.Contains(skipKinds, gvk.Kind) ||
		slices.Contains(skipKinds, object.GetAPIVersion()+"/"+gvk.Kind) {
		return false
	}

	var spec []string

	switch gvk.GroupKind() {
	case schema.GroupKind{Kind: "Pod"}:
		spec = []string{specField}
	case schema.GroupKind{Group: "batch", Kind: "CronJob"}:
		spec = []string{specField, "jobTemplate", specField, "template", specField}
	case schema.GroupKind{Group: appsGroup, Kind: "Deployment"},
		schema.GroupKind{Group: appsGroup, Kind: "DaemonSet"},
		schema.GroupKind{Group: appsGroup, Kind: "ReplicaSet"},
		schema.GroupKind{Group: appsGroup, Kind: "StatefulSet"},
		schema.GroupKind{Group: "batch", Kind: "Job"},
		schema.GroupKind{Kind: "ReplicationController"}:
		spec = []string{specField, "template", specField}
	default:
		return false
	}

	podSpec, _, _ := unstructured.NestedMap(doc, spec...)

	return podSpecHasImage(podSpec)
}

func podSpecHasImage(podSpec map[string]any) bool {
	for _, kind := range []string{"containers", "initContainers", "ephemeralContainers"} {
		containers, _, _ := unstructured.NestedSlice(podSpec, kind)
		for _, item := range containers {
			container, _ := item.(map[string]any)

			image, _, _ := unstructured.NestedString(container, "image")
			if strings.TrimSpace(image) != "" {
				return true
			}
		}
	}

	return false
}
