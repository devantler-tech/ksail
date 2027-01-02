package workload

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"slices"

	"github.com/devantler-tech/ksail/v7/pkg/svc/gitops/kyvernopolicy"
	kustomizev1 "github.com/fluxcd/kustomize-controller/api/v1"
)

type fluxAdmissionApplication struct {
	cluster string
	values  map[string]string
}

type fluxAdmissionParent struct {
	values  map[string]string
	sources []map[string]any
}

func (v *kustomizationValidator) fluxAdmissionApplications(ctx context.Context) (
	map[string][]fluxAdmissionApplication, error,
) {
	deliveries := v.fluxDeliveries()
	roots := fluxRoots(deliveries)
	applications := map[string][]fluxAdmissionApplication{}

	for _, root := range slices.Sorted(maps.Keys(roots)) {
		cluster, err := v.clusterFluxApplications(ctx, root, deliveries)
		if err != nil {
			return nil, fmt.Errorf(
				"resolve values for Flux cluster %s: %w",
				relativeTo(v.dirPath, root),
				err,
			)
		}

		for dir, entries := range cluster {
			applications[dir] = append(applications[dir], entries...)
		}
	}

	return applications, nil
}

// clusterFluxApplications returns values supplied by the files of one cluster.
func (v *kustomizationValidator) clusterFluxApplications(
	ctx context.Context,
	root string,
	deliveries map[string]fluxDelivery,
) (map[string][]fluxAdmissionApplication, error) {
	reached := reachedFolders(deliveries, root, false)
	written := make(map[string][]map[string]any, len(reached))

	var delivered, sources []map[string]any

	for _, dir := range reached {
		documents, err := v.writtenFluxDocuments(ctx, dir, deliveries[dir].documents)
		if err != nil {
			return nil, err
		}

		written[dir] = documents
		sources = append(sources, documents...)
		delivered = append(delivered, deliveries[dir].documents...)
	}

	split, err := fluxSourceMutationPolicies(delivered)
	if err != nil {
		return nil, err
	}

	var engine *kyvernopolicy.Engine
	if len(split.policies) != 0 {
		engine = newKyvernoEngine(split, v.apiCallResponses)
	}

	return v.collectFluxApplications(root, reached, deliveries, written, sources, engine), nil
}

func (v *kustomizationValidator) collectFluxApplications(
	root string,
	reached []string,
	deliveries map[string]fluxDelivery,
	written map[string][]map[string]any,
	sources []map[string]any,
	engine *kyvernopolicy.Engine,
) map[string][]fluxAdmissionApplication {
	cluster := relativeTo(v.dirPath, root)
	applications := map[string][]fluxAdmissionApplication{}
	parentCount := activeFluxParentCount(reached, deliveries)
	// Folders are visited breadth-first, so the single parent of an unambiguous
	// folder is visited before that folder. The root has no known parent values.
	parents := map[string]fluxAdmissionParent{root: {}}
	offset := 0

	for _, dir := range reached {
		parent, knownChain := parents[dir]
		documents := written[dir]
		rendered := v.renderForwardedFluxDocuments(dir, parent.values)
		sourceView := forwardedFluxConfigMaps(sources, parent, offset, documents, rendered)
		offset += len(documents)

		for target, kustomizations := range deliveries[dir].applies {
			for _, kustomization := range kustomizations {
				if !isActive(kustomization) {
					continue
				}

				source := writtenFluxKustomization(kustomization, documents, engine)
				candidate := writtenFluxKustomization(kustomization, rendered, nil)
				forwarded := forwardedFluxValues(source, candidate, parent.values)
				values := fluxAdmissionValues(source, sourceView, engine, forwarded)
				applications[target] = append(applications[target], fluxAdmissionApplication{
					cluster: cluster,
					values:  values,
				})

				// With mutation policies, the offline graph cannot establish what
				// a parent delivered after admission. Keep the existing fallback.
				if engine == nil && source != nil && knownChain && target != root &&
					parentCount[target] == 1 {
					parents[target] = fluxAdmissionParent{values: values, sources: sourceView}
				}
			}
		}
	}

	return applications
}

// Use the cluster's declared sources unless the parent has resolved some of
// them. Replace only this folder's proven sources so siblings stay independent.
func forwardedFluxConfigMaps(
	clusterSources []map[string]any,
	parent fluxAdmissionParent,
	offset int,
	written, rendered []map[string]any,
) []map[string]any {
	sources := parent.sources
	if sources == nil {
		sources = clusterSources
	}

	if len(rendered) == 0 {
		return sources
	}

	var resolved []map[string]any

	for index, document := range written {
		forwarded := forwardedFluxConfigMap(document, rendered, parent.values)
		if forwarded == nil {
			continue
		}

		if resolved == nil {
			resolved = slices.Clone(sources)
		}

		resolved[offset+index] = forwarded
	}

	if resolved == nil {
		return sources
	}

	return resolved
}

func activeFluxParentCount(reached []string, deliveries map[string]fluxDelivery) map[string]int {
	counts := map[string]int{}

	for _, dir := range reached {
		for target, kustomizations := range deliveries[dir].applies {
			for _, kustomization := range kustomizations {
				if isActive(kustomization) {
					counts[target]++
				}
			}
		}
	}

	return counts
}

func (v *kustomizationValidator) renderForwardedFluxDocuments(
	dir string,
	values map[string]string,
) []map[string]any {
	binding := v.plan.bindings[dir]
	if binding == nil || len(values) == 0 {
		return nil
	}

	data, err := substituteFluxAdmission(binding.raw, values, nil)
	if err != nil {
		return nil
	}

	data, err = withCommonMetadata(data, binding.object)
	if err != nil {
		return nil
	}

	return decodeDocuments(data)
}

// writtenFluxDocuments returns the documents of dir before Flux substitutes anything in
// them. A folder without references keeps the documents it delivers, which include the
// ones its HelmReleases render.
func (v *kustomizationValidator) writtenFluxDocuments(
	ctx context.Context,
	dir string,
	delivered []map[string]any,
) ([]map[string]any, error) {
	binding, bound := v.plan.bindings[dir]
	if !bound {
		output, err := v.kustomize.Build(ctx, dir)
		if err != nil {
			return nil, fmt.Errorf("build %s: %w", relativeTo(v.dirPath, dir), err)
		}

		return writtenOrDelivered(output.Bytes(), delivered), nil
	}

	// Without the metadata Flux adds, nothing says how it applies these documents.
	data, err := withCommonMetadata(binding.raw, binding.object)
	if err != nil {
		return nil, nil //nolint:nilerr // Nothing is known, and the schema pass reports the build.
	}

	return writtenOrDelivered(data, delivered), nil
}

func writtenOrDelivered(written []byte, delivered []map[string]any) []map[string]any {
	if bytes.Contains(written, []byte("$")) {
		return decodeDocuments(written)
	}

	return delivered
}

// writtenFluxKustomization finds how the folder writes a Kustomization that it delivers.
// It returns nil when the folder doesn't write exactly one with that name, or when a
// policy may change it, because then none of its values are known.
func writtenFluxKustomization(
	delivered *kustomizev1.Kustomization,
	documents []map[string]any,
	engine *kyvernopolicy.Engine,
) *kustomizev1.Kustomization {
	var found *kustomizev1.Kustomization

	for _, document := range documents {
		kustomization, isFlux, err := decodeFluxKustomization(document)
		if err != nil || !isFlux || kustomization.Name != delivered.Name ||
			kustomization.Namespace != delivered.Namespace {
			continue
		}

		if found != nil || (engine != nil && engine.MayMutateAdmission(document)) {
			return nil
		}

		found = kustomization
	}

	return found
}

func fluxSourceMutationPolicies(documents []map[string]any) (kyvernoSplit, error) {
	var split kyvernoSplit

	for _, document := range documents {
		if !kyvernopolicy.IsPolicy(document) {
			continue
		}

		policy, err := kyvernopolicy.DecodePolicy(document)
		if err != nil {
			return kyvernoSplit{}, fmt.Errorf("load Kyverno policy for Flux sources: %w", err)
		}

		if policy.GetSpec().HasMutateStandard() {
			split.policies = append(split.policies, policy)
		}
	}

	return split, nil
}
