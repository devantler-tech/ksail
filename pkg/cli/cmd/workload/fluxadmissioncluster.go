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

// clusterFluxApplications returns the values that each folder of one cluster gets. Only
// what is written in the cluster's files counts as a value: one that a parent
// Kustomization or a mutation policy fills in stays unknown.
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

	cluster := relativeTo(v.dirPath, root)
	applications := map[string][]fluxAdmissionApplication{}

	for _, dir := range reached {
		for target, kustomizations := range deliveries[dir].applies {
			for _, kustomization := range kustomizations {
				if !isActive(kustomization) {
					continue
				}

				source := writtenFluxKustomization(kustomization, written[dir], engine)
				applications[target] = append(applications[target], fluxAdmissionApplication{
					cluster: cluster,
					values:  fluxAdmissionValues(source, sources, engine),
				})
			}
		}
	}

	return applications, nil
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
