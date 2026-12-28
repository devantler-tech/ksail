package workload

import (
	"bytes"
	"fmt"
	"maps"
	"reflect"
	"slices"

	kustomizev1 "github.com/fluxcd/kustomize-controller/api/v1"
)

type fluxAdmissionApplication struct {
	cluster string
	values  map[string]string
}

func (v *kustomizationValidator) fluxAdmissionApplications() (
	map[string][]fluxAdmissionApplication, error,
) {
	deliveries := v.fluxDeliveries()
	roots := fluxRoots(deliveries)
	applications := map[string][]fluxAdmissionApplication{}

	for _, root := range slices.Sorted(maps.Keys(roots)) {
		cluster, err := v.resolveFluxAdmissionCluster(root, deliveries)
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

// resolveFluxAdmissionCluster follows Kustomizations as they are delivered, so
// a substituted child or ConfigMap supplies its actual values to the next round.
// Start with the schema-pass graph and resolve a separate graph for each cluster.
func (v *kustomizationValidator) resolveFluxAdmissionCluster(
	root string,
	initial map[string]fluxDelivery,
) (map[string][]fluxAdmissionApplication, error) {
	deliveries := initial
	for range maxFluxBindingRounds {
		applications := v.clusterFluxApplications(root, deliveries)
		next := maps.Clone(initial)

		for dir, entries := range applications {
			binding := v.plan.bindings[dir]
			if !bytes.Contains(binding.raw, []byte("${")) ||
				!slices.ContainsFunc(
					entries,
					func(entry fluxAdmissionApplication) bool { return len(entry.values) != 0 },
				) {
				continue
			}

			delivery, err := v.substitutedFluxDelivery(binding, initial[dir], entries)
			if err != nil {
				return nil, err
			}

			next[dir] = delivery
		}

		if reflect.DeepEqual(next, deliveries) {
			return applications, nil
		}

		deliveries = next
	}

	return nil, fmt.Errorf("%w: post-build sources did not converge", ErrFluxFieldNotModelled)
}

func (v *kustomizationValidator) clusterFluxApplications(
	root string,
	deliveries map[string]fluxDelivery,
) map[string][]fluxAdmissionApplication {
	reached := reachedFolders(deliveries, root, false)

	var documents []map[string]any

	for _, dir := range reached {
		documents = append(documents, deliveries[dir].documents...)
	}

	cluster := relativeTo(v.dirPath, root)
	applications := map[string][]fluxAdmissionApplication{}

	for _, dir := range reached {
		for target, kustomizations := range deliveries[dir].applies {
			for _, kustomization := range kustomizations {
				if isActive(kustomization) {
					applications[target] = append(applications[target], fluxAdmissionApplication{
						cluster: cluster,
						values:  fluxAdmissionValues(kustomization, documents),
					})
				}
			}
		}
	}

	return applications
}

func (v *kustomizationValidator) substitutedFluxDelivery(
	binding *fluxBinding,
	initial fluxDelivery,
	entries []fluxAdmissionApplication,
) (fluxDelivery, error) {
	var documents []map[string]any

	for _, entry := range entries {
		if len(entry.values) == 0 {
			documents = append(documents, initial.documents...)

			continue
		}

		data, err := substituteFluxAdmission(binding.raw, entry.values, nil, true)
		if err != nil {
			return fluxDelivery{}, binding.wrap(err)
		}

		data, err = withCommonMetadata(data, binding.object)
		if err != nil {
			return fluxDelivery{}, binding.wrap(err)
		}

		documents = append(documents, decodeDocuments(data)...)
	}

	applies := v.fluxApplies(documents)
	if !sameFluxApplicationTargets(applies, initial.applies) {
		return fluxDelivery{}, binding.wrap(
			fmt.Errorf(
				"%w: post-build substitution changes child Kustomization targets",
				ErrFluxFieldNotModelled,
			),
		)
	}

	return fluxDelivery{documents: documents, applies: applies}, nil
}

// The bindings model composition and identity from the schema-pass graph.
// Keep post-build source evaluation on that graph's binding targets.
func sameFluxApplicationTargets(
	given map[string][]*kustomizev1.Kustomization,
	initial map[string][]*kustomizev1.Kustomization,
) bool {
	return maps.EqualFunc(given, initial, func(current, base []*kustomizev1.Kustomization) bool {
		for _, kustomization := range current {
			if !slices.ContainsFunc(base, func(original *kustomizev1.Kustomization) bool {
				spec := kustomization.Spec
				spec.PostBuild = original.Spec.PostBuild

				return kustomization.Name == original.Name &&
					kustomization.Namespace == original.Namespace &&
					reflect.DeepEqual(spec, original.Spec)
			}) {
				return false
			}
		}

		return true
	})
}
