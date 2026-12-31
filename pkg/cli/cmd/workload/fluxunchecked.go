package workload

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/devantler-tech/ksail/v7/pkg/fsutil"
	kustomizev1 "github.com/fluxcd/kustomize-controller/api/v1"
	"github.com/spf13/cobra"
)

// warnUncheckedFluxVariables names the Flux Kustomizations whose variables
// checkFluxVariables does not see, so that a pass does not look like they are
// defined: those that read a source with another name than flux-system, and those in
// a plain file that nothing delivers. Only a Kustomization that substitutes variables
// in a folder of the validated tree counts.
func (v *kustomizationValidator) warnUncheckedFluxVariables(
	cmd *cobra.Command,
	yamlFiles []string,
) {
	warnings := map[string]struct{}{}

	for dir, delivery := range v.fluxDeliveries() {
		_, bound := v.plan.bindings[dir]

		// What a folder includes is read in the output of that folder.
		if _, entry := v.plan.entries[dir]; entry || bound {
			v.noteOtherSources(dir, delivery.documents, warnings)
		}
	}

	for _, file := range v.undeliveredFiles(yamlFiles) {
		v.notePlainFile(file, warnings)
	}

	writeFluxWarnings(cmd, warnings)
}

// noteOtherSources adds a warning for each of documents, which dir delivers, that
// reads a source KSail does not know to be this repository.
func (v *kustomizationValidator) noteOtherSources(
	dir string,
	documents []map[string]any,
	warnings map[string]struct{},
) {
	for _, document := range documents {
		kustomization, target := v.substitutingKustomization(document)
		if kustomization == nil || fromOwnSource(kustomization) {
			continue
		}

		warnings[fmt.Sprintf(
			"could not check the Flux variables in %s: Flux Kustomization %s/%s (from %s) "+
				"reads %s, and only %s/%s is known to be this repository",
			target, kustomization.Namespace, kustomization.Name, relativeTo(v.dirPath, dir),
			describeSource(kustomization), fluxSystemNamespace, fluxSystemSource,
		)] = struct{}{}
	}
}

// notePlainFile adds a warning for each Flux Kustomization in file, which no
// kustomization delivers.
func (v *kustomizationValidator) notePlainFile(file string, warnings map[string]struct{}) {
	data, err := fsutil.ReadFileSafe(v.dirPath, file)
	if err != nil {
		return // The checks of the file itself report this.
	}

	for _, document := range decodeDocuments(data) {
		kustomization, target := v.substitutingKustomization(document)
		if kustomization == nil {
			continue
		}

		warnings[fmt.Sprintf(
			"could not check the Flux variables in %s: Flux Kustomization %s/%s is in %s, "+
				"which no kustomization.yaml includes",
			target, kustomization.Namespace, kustomization.Name, relativeTo(v.dirPath, file),
		)] = struct{}{}
	}
}

// substitutingKustomization returns document when it is a Flux Kustomization that
// substitutes variables in a folder below its source root, and that folder's name.
// The root of another source does not count: every repository has one, so it says
// nothing about whether the Kustomization reads this one.
func (v *kustomizationValidator) substitutingKustomization(
	document map[string]any,
) (*kustomizev1.Kustomization, string) {
	kustomization, isFlux, err := decodeFluxKustomization(document)
	if err != nil || !isFlux || !substitutesVariables(kustomization) {
		return nil, ""
	}

	dir, relative, err := resolveBindingDir(
		v.dirPath, v.sourceRoots, kustomization, kustomization.Name,
	)
	if err != nil || (!fromOwnSource(kustomization) && dir == v.sourceRoots.of(kustomization)) {
		return nil, ""
	}

	return kustomization, filepath.ToSlash(relative)
}

// substitutesVariables reports whether Flux substitutes variables in what
// kustomization applies.
func substitutesVariables(kustomization *kustomizev1.Kustomization) bool {
	if kustomization.Spec.PostBuild == nil || !isActive(kustomization) {
		return false
	}

	defined, missing := fluxVariables(kustomization, nil)

	return len(defined)+len(missing) > 0 ||
		kustomization.GetSubstituteStrategy() == kustomizev1.SubstituteStrategyAlways
}

// undeliveredFiles returns the files that no kustomization delivers and that lie in a
// folder without one. A file next to a kustomization that does not list it was left
// out on purpose.
func (v *kustomizationValidator) undeliveredFiles(yamlFiles []string) []string {
	included := map[string]struct{}{}

	for _, dir := range v.kustomizations {
		if kustomization, ok := readKustomization(v.dirPath, dir); ok {
			for _, resource := range kustomization.Resources {
				included[filepath.Join(dir, resource)] = struct{}{}
			}
		}
	}

	// Flux includes the files below a folder it generates a kustomization for.
	generated := v.plan.generatedTargets()

	return slices.DeleteFunc(slices.Clone(yamlFiles), func(file string) bool {
		_, listed := included[file]

		return listed || slices.Contains(v.kustomizations, filepath.Dir(file)) ||
			slices.ContainsFunc(generated, func(dir string) bool {
				return strings.HasPrefix(file, dir+string(filepath.Separator))
			})
	})
}

// describeSource names the source kustomization reads.
func describeSource(kustomization *kustomizev1.Kustomization) string {
	source := kustomization.Spec.SourceRef

	namespace := source.Namespace
	if namespace == "" {
		namespace = kustomization.Namespace
	}

	return source.Kind + " " + namespace + "/" + source.Name
}
