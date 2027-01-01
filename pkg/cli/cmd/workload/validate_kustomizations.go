package workload

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"

	"github.com/devantler-tech/ksail/v7/pkg/client/kubeconform"
	"github.com/devantler-tech/ksail/v7/pkg/notify"
	"github.com/spf13/cobra"
)

var errKyvernoKustomizationRequired = errors.New(
	"no kustomizations found (add a kustomization.yaml to evaluate Kyverno policies)",
)

// runTree checks the kustomizations of a directory, if it has any, and warns about
// the Flux variables in yamlFiles and elsewhere that this does not check. An
// enabled Kyverno check also reports when there is no kustomization to evaluate.
func (v *kustomizationValidator) runTree(
	ctx context.Context,
	cmd *cobra.Command,
	kustomizations []string,
	yamlFiles []string,
	progressOpts []notify.ProgressOption,
) error {
	var err error

	if len(kustomizations) > 0 || v.coverage != nil {
		err = v.run(ctx, cmd, kustomizations, progressOpts)
	} else if v.kyverno {
		err = reportMissingKyvernoKustomization(cmd)
	}

	v.warnUncheckedFluxVariables(cmd, yamlFiles)

	return err
}

func reportMissingKyvernoKustomization(cmd *cobra.Command) error {
	if cmd.Flags().Changed(kyvernoPoliciesFlagName) {
		return errKyvernoKustomizationRequired
	}

	notify.WriteMessage(notify.Message{
		Type:    notify.WarningType,
		Content: errKyvernoKustomizationRequired.Error(),
		Writer:  cmd.OutOrStdout(),
	})

	return nil
}

// run builds every kustomization directory in parallel, decides from those
// outputs how Flux applies each folder, checks every folder in the form it is
// applied, and runs the Kyverno pass. Render degradations are reported last so
// the warnings do not interleave with the progress groups' ANSI output, and so
// the ones added while rendering Flux-composed outputs are reported too.
func (v *kustomizationValidator) run(
	ctx context.Context,
	cmd *cobra.Command,
	kustomizations []string,
	progressOpts []notify.ProgressOption,
) error {
	v.kustomizations = kustomizations
	v.built = map[string]builtManifests{}
	v.buildFailures = map[string]error{}
	v.passed = map[string]struct{}{}

	progressOpts = append(slices.Clone(progressOpts), notify.WithCountLabel("kustomizations"))

	buildErr := runParallelValidation(
		ctx, cmd, kustomizations, v.dirPath, "Inspecting kustomization inputs", "🔨",
		v.build,
		append(slices.Clone(progressOpts), notify.WithLabels(notify.ProgressLabels{
			Pending: "pending", Running: "building", Completed: "inspected",
		}))...,
	)

	// The configured Flux sync applies its entrypoint in standalone form.
	var standaloneEntry string
	if v.coverage != nil {
		standaloneEntry = v.coverage.dir
	}

	plan, bindingErr := planFluxBindings(
		v.dirPath,
		v.sourceRoots,
		v.kustomizations,
		v.renderedOutputs(),
		v.composer(ctx),
		standaloneEntry,
	)
	v.plan = plan
	v.composedOnly = v.findComposedOnly(ctx, bindingErr)
	delete(v.composedOnly, standaloneEntry)

	// Report each folder's build and validation verdict after determining how
	// the cluster receives it.
	checkErr := runParallelValidation(
		ctx, cmd, v.checkTargets(), v.dirPath, "Validating kustomizations", "✅",
		v.check,
		progressOpts...,
	)

	err := errors.Join(buildErr, checkErr)
	if err != nil {
		err = fmt.Errorf("kustomization validation failed: %w", err)
	}

	// The Kyverno pass still runs when another kustomization failed, so its own
	// verdicts are reported in the same run.
	kyvernoErr := v.runKyverno(ctx, cmd, bindingErr, progressOpts)

	v.sink.report(cmd)

	err = errors.Join(err, v.checkFluxVariables(cmd, bindingErr), kyvernoErr)
	if err != nil {
		return err
	}

	return v.checkFluxWorkloadCoverage(ctx)
}

// build records the standalone output or failure for Flux binding and validation.
func (v *kustomizationValidator) build(ctx context.Context, kustDir string) error {
	data, attribution, err := v.manifests(ctx, kustDir)
	if ctx.Err() != nil {
		return fmt.Errorf("build kustomization: %w", ctx.Err())
	}

	v.mu.Lock()
	defer v.mu.Unlock()

	if err != nil {
		v.buildFailures[kustDir] = simplifyBuildError(err, v.dirPath)

		return nil
	}

	v.built[kustDir] = builtManifests{data: data, attribution: attribution}

	return nil
}

// renderedOutputs are the built folders' outputs as they are on disk.
func (v *kustomizationValidator) renderedOutputs() map[string][]byte {
	outputs := make(map[string][]byte, len(v.built))
	for dir, manifests := range v.built {
		outputs[dir] = manifests.data
	}

	return outputs
}

// checkTargets includes discovered folders and the folders Flux builds from
// generated kustomizations. Discovery also includes failed standalone builds
// that have a composed output or a build error to report.
func (v *kustomizationValidator) checkTargets() []string {
	dirs := append(slices.Clone(v.kustomizations), v.plan.generatedTargets()...)
	slices.Sort(dirs)

	return slices.Compact(dirs)
}

// check runs the schema and --rules CEL checks on a folder as the cluster
// receives it: its own output, its output as a Flux Kustomization composes it,
// or both when an entry also includes the folder and so applies it uncomposed.
func (v *kustomizationValidator) check(ctx context.Context, dir string) error {
	buildErr := v.buildFailures[dir]
	if buildErr != nil && !v.judgedComposed(dir) {
		return buildErr
	}

	err := v.checkForms(ctx, dir)
	if err != nil {
		return err
	}

	v.mu.Lock()
	defer v.mu.Unlock()

	v.passed[dir] = struct{}{}

	return nil
}

func (v *kustomizationValidator) checkForms(ctx context.Context, dir string) error {
	manifests, built := v.built[dir]
	if built && !v.judgedComposed(dir) {
		err := v.checkDocuments(ctx, dir, manifests.data, manifests.attribution)
		if err != nil {
			return simplifyBuildError(err, v.dirPath)
		}
	}

	binding, bound := v.plan.bindings[dir]
	if !bound {
		return nil
	}

	if !binding.composed() {
		// Flux applies the folder as it is on disk, but builds it confined to the
		// source: a reference outside the source fails there, so it fails here.
		output, err := v.kustomize.BuildFlux(ctx, binding.root, dir, binding.object)
		if err != nil {
			return binding.wrap(err)
		}

		binding.raw = output.Bytes()

		return nil
	}

	data, attribution, err := binding.render(dir, v.composer(ctx))
	if err != nil {
		return err
	}

	return v.checkDocuments(ctx, binding.source(dir), data, attribution)
}

// checkDocuments runs the schema checks and then the --rules CEL checks on data,
// with the same kind exclusions and render attribution, so a skipped kind cannot
// surface a CEL failure and a rendered document is traced to its HelmRelease.
// The options are copied, since the checks fan out concurrently.
func (v *kustomizationValidator) checkDocuments(
	ctx context.Context,
	source string,
	data []byte,
	attribution map[string]string,
) error {
	opts := kubeconform.ValidationOptions{}
	if v.opts != nil {
		opts = *v.opts
	}

	if attribution != nil {
		opts.Attribution = attribution
	}

	err := v.kubeconform.ValidateBytes(ctx, source, data, &opts)
	if err != nil {
		return fmt.Errorf("validate manifests: %w", err)
	}

	return evaluateCELDocuments(v.engine, data, source, opts.SkipKinds, v.celSink, opts.Attribution)
}

// excludeComposedFiles removes from yamlFiles the resource files of every folder
// the cluster receives only as Flux composes it. Those documents were checked in
// that form, and their form on disk is never applied. A file outside the folder keeps
// its check: another folder may apply it.
func (v *kustomizationValidator) excludeComposedFiles(yamlFiles []string) []string {
	composed := map[string]struct{}{}

	for dir := range v.composedOnly {
		kust, ok := readKustomization(v.dirPath, dir)
		if !ok {
			continue
		}

		for _, resource := range kust.Resources {
			if filepath.IsLocal(resource) {
				composed[filepath.Join(dir, resource)] = struct{}{}
			}
		}
	}

	return filterPatchFiles(yamlFiles, composed)
}

// runKyverno evaluates every checked folder against its own Kyverno policies and
// the cluster-scoped ones every other output renders, giving each the Namespaces
// the others render too (see kyvernoShared). bindingErr holds the bindings' named
// diagnostics, which decide admission and so are reported here. It is a no-op
// when the pass is disabled or no folder passed its checks.
func (v *kustomizationValidator) runKyverno(
	ctx context.Context,
	cmd *cobra.Command,
	bindingErr error,
	progressOpts []notify.ProgressOption,
) error {
	if !v.kyverno || len(v.passed) == 0 {
		return nil
	}

	outputs := v.admittedOutputs(ctx)

	variants, err := v.fluxAdmissionVariants(ctx)
	if err != nil {
		return errors.Join(bindingErr, err)
	}

	shared := v.kyvernoContext(ctx, outputs)
	clusterContexts := v.kyvernoClusterContexts(ctx, outputs, variants)

	dirs := slices.DeleteFunc(slices.Sorted(maps.Keys(v.passed)), func(dir string) bool {
		return !v.plan.target(dir)
	})

	err = runParallelValidation(
		ctx, cmd, dirs, v.dirPath, "Evaluating Kyverno policies", "🛡️",
		func(taskCtx context.Context, dir string) error {
			if versions := variants[dir]; len(versions) > 0 {
				return v.evaluateFluxAdmissionVariants(taskCtx, dir, versions, clusterContexts)
			}

			return v.evaluateKyvernoTarget(taskCtx, dir, shared)
		},
		progressOpts...,
	)
	if err != nil {
		err = fmt.Errorf("kyverno policy evaluation failed: %w", err)
	}

	if bindingErr != nil {
		bindingErr = fmt.Errorf("flux Kustomization binding failed: %w", bindingErr)
	}

	return errors.Join(bindingErr, err)
}

// evaluateKyvernoTarget evaluates one folder's admission. A folder a Flux
// Kustomization binds is evaluated as Flux applies it: composed with its
// targetNamespace and patches, as its identity. Without bindings in the tree
// every folder is evaluated as rendered with no identity, as before; with
// bindings, a failure in an unbound folder is named as such.
func (v *kustomizationValidator) evaluateKyvernoTarget(
	ctx context.Context,
	dir string,
	shared kyvernoShared,
) error {
	var skipKinds []string
	if v.opts != nil {
		skipKinds = v.opts.SkipKinds
	}

	manifests := v.built[dir]

	binding, bound := v.plan.bindings[dir]
	if !bound {
		err := evaluateKyvernoDocuments(
			ctx, true, manifests.data, dir, skipKinds, v.kyvernoSink,
			manifests.attribution, shared, v.apiCallResponses, nil,
		)
		if err != nil && v.plan.active {
			return fmt.Errorf(
				"%w: %s is evaluated with no admission identity: %w",
				ErrUnboundFluxKustomization, dir, err,
			)
		}

		return err
	}

	data, attribution := manifests.data, manifests.attribution

	if binding.composed() {
		var err error

		data, attribution, err = binding.render(dir, v.composer(ctx))
		if err != nil {
			return err
		}
	}

	return evaluateKyvernoDocuments(
		ctx, true, data, binding.source(dir), skipKinds, v.kyvernoSink,
		attribution, shared, v.apiCallResponses, &binding.identity,
	)
}
