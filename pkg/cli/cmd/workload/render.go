package workload

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/devantler-tech/ksail/v7/pkg/client/helm"
	"github.com/devantler-tech/ksail/v7/pkg/client/kubeconform"
	"github.com/devantler-tech/ksail/v7/pkg/client/kustomize"
	"github.com/devantler-tech/ksail/v7/pkg/notify"
	"github.com/devantler-tech/ksail/v7/pkg/svc/gitops/render"
	"github.com/spf13/cobra"
)

// renderedManifestPerm is the permission for the rendered manifests file written
// to the scan temp directory.
const renderedManifestPerm = 0o600

// gitopsRenderer expands a kustomization directory into the manifests Flux
// actually applies: Kustomize build, Flux variable substitution, then in-process
// Helm rendering of HelmReleases. It is shared by the validate and scan commands.
type gitopsRenderer struct {
	build      func(context.Context, string) (*bytes.Buffer, error)
	chartCache *render.ChartCache
	// Validation shares its effective options before CRD discovery and rendering.
	validationOptions *kubeconform.ValidationOptions
	discoveringCRDs   bool

	// tree is the validated directory, whose kustomizations lend each other their chart
	// sources. Empty leaves every kustomization on its own. sourceRoots are where the paths
	// of its Flux Kustomizations resolve.
	tree              string
	sourceRoots       fluxSourceRoots
	sharedSourcesOnce sync.Once
	sharedSources     *render.SharedSources

	// CRD discovery retains each complete result for the following validation pass.
	// Parallel consumers remove their entries as validation takes ownership of them.
	preparedMu sync.Mutex
	prepared   map[string]preparedRender
}

type preparedRender struct {
	result render.Result
	err    error
}

// newGitOpsRenderer constructs a renderer. The kustomize client is stateless and
// safe to share across goroutines; the Helm template client is created per
// kustomization in expand (see below). The chart cache is created once here so a
// chart referenced by several kustomizations in this run is templated once; it
// is scoped to this renderer (one run) so a floating chart version can't go
// stale across runs.
func newGitOpsRenderer() *gitopsRenderer {
	return &gitopsRenderer{
		build:      kustomize.NewClient().Build,
		chartCache: render.NewChartCache(),
	}
}

// prepare renders once for CRD discovery and retains the same outcome for validation.
// Results are read-only, including provenance and degradations. Errors are retained too:
// a discovery warning must become a validation failure, not an implicit second attempt.
func (g *gitopsRenderer) prepare(ctx context.Context, kustDir string) (render.Result, error) {
	result, err := g.expand(ctx, kustDir)

	g.preparedMu.Lock()
	defer g.preparedMu.Unlock()

	if g.prepared == nil {
		g.prepared = make(map[string]preparedRender)
	}

	g.prepared[kustDir] = preparedRender{result: result, err: err}

	return result, err
}

// takePrepared transfers the discovery result to its validation consumer. The map is
// scoped to one renderer/run, and entries are never reused after validation consumes them.
func (g *gitopsRenderer) takePrepared(kustDir string) (preparedRender, bool) {
	g.preparedMu.Lock()
	defer g.preparedMu.Unlock()

	prepared, found := g.prepared[kustDir]
	delete(g.prepared, kustDir)

	if len(g.prepared) == 0 {
		g.prepared = nil
	}

	return prepared, found
}

// expand consumes a prepared result or builds, substitutes, and Helm-renders a directory. The
// kustomize build error is returned unwrapped so the caller's simplifyBuildError
// can strip the verbose "kustomize build <path>:" prefix.
//
// A fresh Helm template client is created per call: helm's action.Configuration
// is not safe for concurrent use, and validate renders kustomizations in
// parallel, so each render must be isolated. Construction needs no cluster
// access and is cheap.
func (g *gitopsRenderer) expand(ctx context.Context, kustDir string) (render.Result, error) {
	err := ctx.Err()
	if err != nil {
		return render.Result{}, fmt.Errorf("render cancelled: %w", err)
	}

	if prepared, found := g.takePrepared(kustDir); found {
		return prepared.result, prepared.err
	}

	output, err := g.build(ctx, kustDir)
	if err != nil {
		return render.Result{}, err
	}

	return g.expandBuilt(ctx, output.Bytes())
}

// expandBuilt substitutes and Helm-renders already-built kustomize output. It never
// consults the prepared results, which belong to the directory as built on disk.
func (g *gitopsRenderer) expandBuilt(ctx context.Context, output []byte) (render.Result, error) {
	expanded, err := expandValidationSubstitutionsForStage(
		ctx, output, g.validationOptions, g.discoveringCRDs,
	)
	if err != nil {
		return render.Result{}, fmt.Errorf("prepare validation schemas: %w", err)
	}

	return g.renderExpanded(ctx, expanded)
}

// renderExpanded renders HelmReleases after the caller has substituted Flux values.
func (g *gitopsRenderer) renderExpanded(ctx context.Context, data []byte) (render.Result, error) {
	helmClient, err := helm.NewTemplateOnlyClient()
	if err != nil {
		return render.Result{}, fmt.Errorf("create helm template client: %w", err)
	}

	opts := render.Options{
		Resolver: render.NewHelmChartResolver(
			helmClient,
			render.WithChartCache(g.chartCache),
		),
	}
	if g.tree != "" {
		opts.SharedSources = func() *render.SharedSources { return g.treeSources(ctx) }
	}

	result, err := render.Expand(ctx, data, opts)
	if err != nil {
		return render.Result{}, fmt.Errorf("expand HelmReleases: %w", err)
	}

	return result, nil
}

// treeSources returns the chart sources of the tree, collected once per run.
func (g *gitopsRenderer) treeSources(ctx context.Context) *render.SharedSources {
	g.sharedSourcesOnce.Do(func() {
		g.sharedSources = render.NewSharedSources()

		for _, output := range g.appliedOutputs(ctx) {
			g.sharedSources.Add(output)
		}
	})

	return g.sharedSources
}

// appliedOutputs builds every folder of the tree as Flux applies it, without rendering
// its charts. A folder that a Flux Kustomization composes counts as composed, and one
// that others only include is left out. So is one that does not build: its own check
// reports why.
func (g *gitopsRenderer) appliedOutputs(ctx context.Context) [][]byte {
	kustomizations, err := findKustomizations(g.tree)
	if err != nil {
		return nil
	}

	built := make(map[string][]byte, len(kustomizations))

	for _, dir := range kustomizations {
		output, err := g.build(ctx, dir)
		if err != nil {
			continue
		}

		data, err := g.substitute(ctx, output)
		if err == nil {
			built[dir] = data
		}
	}

	client := kustomize.NewClient()
	compose := func(dir string, binding *fluxBinding) ([]byte, map[string]string, error) {
		output, err := client.BuildFlux(ctx, binding.root, dir, binding.object)
		if err != nil {
			return nil, nil, binding.wrap(err)
		}

		data, err := g.substitute(ctx, output)

		return data, nil, err
	}

	// The checks of the tree report a Flux Kustomization that fails.
	plan, _ := planFluxBindings(g.tree, g.sourceRoots, kustomizations, built, compose, "")

	var outputs [][]byte

	for _, dir := range append(kustomizations, plan.generatedTargets()...) {
		if !plan.target(dir) {
			continue
		}

		data := built[dir]
		if binding, bound := plan.bindings[dir]; bound && binding.composed() {
			data, _, _ = binding.render(dir, compose) // Nothing when it fails.
		}

		outputs = append(outputs, data)
	}

	return outputs
}

// substitute fills in the Flux variables of a kustomize build.
func (g *gitopsRenderer) substitute(ctx context.Context, output *bytes.Buffer) ([]byte, error) {
	return expandValidationSubstitutionsForStage(
		ctx, output.Bytes(), g.validationOptions, g.discoveringCRDs,
	)
}

// renderToTempDir renders one kustomization directory to a fresh temp directory
// and returns it together with a cleanup func, so a file-based scanner
// (kubescape) can read the actually-applied manifests. Non-silent render
// degradations are warned to the user. The caller must invoke cleanup (e.g. via
// defer) to remove the temp directory.
func (g *gitopsRenderer) renderToTempDir(
	ctx context.Context,
	cmd *cobra.Command,
	kustDir string,
) (string, func(), error) {
	result, err := g.expand(ctx, kustDir)
	if err != nil {
		return "", nil, fmt.Errorf("render %q: %w", kustDir, err)
	}

	tmpDir, err := os.MkdirTemp("", "ksail-scan-*")
	if err != nil {
		return "", nil, fmt.Errorf("create scan temp dir: %w", err)
	}

	cleanup := func() { _ = os.RemoveAll(tmpDir) }

	manifestPath := filepath.Join(tmpDir, "manifests.yaml")

	err = os.WriteFile(manifestPath, result.Bytes(), renderedManifestPerm)
	if err != nil {
		cleanup()

		return "", nil, fmt.Errorf("write rendered manifests: %w", err)
	}

	warnDegradations(cmd, result.Degradations)

	return tmpDir, cleanup, nil
}

// degradationSink collects render degradations across parallel validation tasks
// so they can be reported once after the progress group completes (emitting
// mid-group would interleave with the ANSI progress display).
type degradationSink struct {
	mu   sync.Mutex
	list []render.Degradation
}

// add records degradations from one render result for later reporting.
func (s *degradationSink) add(degradations []render.Degradation) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.list = append(s.list, degradations...)
}

// report warns about all collected degradations.
func (s *degradationSink) report(cmd *cobra.Command) {
	s.mu.Lock()
	defer s.mu.Unlock()

	warnDegradations(cmd, s.list)
}

// warnDegradations keeps detailed warnings and combines missing chart sources
// into one coverage warning across the rendered targets.
func warnDegradations(cmd *cobra.Command, degradations []render.Degradation) {
	missingSources := map[string]struct{}{}

	for _, degradation := range degradations {
		if errors.Is(degradation.Err, render.ErrSourceNotFound) {
			missingSources[degradation.HelmRelease] = struct{}{}

			continue
		}

		if degradation.Silent {
			continue
		}

		content := "skipped Helm render for HelmRelease %s (validating the resource as-is): %s"

		switch degradation.Kind {
		case render.DegradationPartialValues:
			content = "rendered HelmRelease %s with incomplete values — valuesFrom %s " +
				"could not be resolved offline (cluster-managed or in another kustomization); " +
				"validation/scan may differ from the cluster"
		case render.DegradationMissingValuesKey:
			// The referent IS in the repo, so pointing at cluster-managed sources
			// would misdirect; the actionable cause is the key itself (often a typo).
			content = "rendered HelmRelease %s with incomplete values — valuesFrom %s " +
				"is in the repo but has no such key (Flux fails reconciliation on a " +
				"missing valuesKey, even when the reference is optional); " +
				"validation/scan may differ from the cluster"
		case render.DegradationSkippedRender:
		}

		notify.WriteMessage(notify.Message{
			Type:    notify.WarningType,
			Content: content,
			Args:    []any{degradation.HelmRelease, degradation.Reason},
			Writer:  cmd.ErrOrStderr(),
		})
	}

	if len(missingSources) > 0 {
		names := slices.Sorted(maps.Keys(missingSources))
		notify.WriteMessage(notify.Message{
			Type: notify.WarningType,
			Content: "HelmRelease charts not rendered offline because their sources were missing " +
				"or differ between kustomizations (%d): %s",
			Args:   []any{len(names), strings.Join(names, ", ")},
			Writer: cmd.ErrOrStderr(),
		})
	}
}
