package kyvernopolicy

import (
	"slices"

	kyvernov1 "github.com/kyverno/kyverno/api/kyverno/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
)

// namespaceSelectorKnown reports whether the selector's result is determined by
// Kubernetes' immutable namespace-name label alone.
func namespaceSelectorKnown(selector *metav1.LabelSelector, namespace string) bool {
	var known labels.Set
	if namespace != "" {
		known = namespaceForMatching(namespace).Labels
	}

	return selectorKnown(selector, known)
}

// selectorKnown treats keys missing from known as unknown. A false requirement
// on a known key decides an AND selector even when other keys are unknown.
func selectorKnown(selector *metav1.LabelSelector, known labels.Set) bool {
	if selector == nil {
		return true
	}

	parsed, err := metav1.LabelSelectorAsSelector(selector)
	if err != nil {
		return false
	}

	requirements, selectable := parsed.Requirements()
	if !selectable {
		return false
	}

	unknown := false

	for _, requirement := range requirements {
		if !known.Has(requirement.Key()) {
			unknown = true

			continue
		}

		if !requirement.Matches(known) {
			return true
		}
	}

	return !unknown
}

// namespaceSelectorExcludes reports whether the namespace-name label alone
// decides the selector as not matching, so the policy cannot select documents
// in that namespace.
func namespaceSelectorExcludes(selector *metav1.LabelSelector, namespace string) bool {
	if selector == nil || namespace == "" {
		return false
	}

	parsed, err := metav1.LabelSelectorAsSelector(selector)
	if err != nil {
		return false
	}

	requirements, _ := parsed.Requirements()
	known := labels.Set{corev1.LabelMetadataName: namespace}

	return slices.ContainsFunc(requirements, func(requirement labels.Requirement) bool {
		return requirement.Key() == corev1.LabelMetadataName && !requirement.Matches(known)
	})
}

// policyNamespaceSelectorsKnown requires every selector to be decidable before
// passing partial labels to Kyverno, including exclusions and action overrides.
func policyNamespaceSelectorsKnown(policy kyvernov1.PolicyInterface, known labels.Set) bool {
	spec := policy.GetSpec()
	selectors := overrideNamespaceSelectors(spec.ValidationFailureActionOverrides)

	for _, rule := range spec.Rules {
		selectors = append(selectors, matchNamespaceSelectors(&rule.MatchResources)...)
		selectors = append(selectors, matchNamespaceSelectors(rule.ExcludeResources)...)

		if rule.Validation != nil {
			selectors = append(selectors,
				overrideNamespaceSelectors(rule.Validation.FailureActionOverrides)...)
		}
	}

	return !slices.ContainsFunc(selectors, func(selector *metav1.LabelSelector) bool {
		return !selectorKnown(selector, known)
	})
}

// unchangedNamespaceLabels keeps declared labels that survive the mutations
// applied offline and are outside the writes of the omitted mutations.
func unchangedNamespaceLabels(
	name string, rendered, admitted map[string]any, unknownKeys map[string]struct{},
) labels.Set {
	declared, _, renderErr := unstructured.NestedStringMap(rendered, metadataField, labelsField)

	current, _, admitErr := unstructured.NestedStringMap(admitted, metadataField, labelsField)
	if renderErr != nil || admitErr != nil {
		return nil
	}

	known := labels.Set{}

	for key, value := range declared {
		_, unknown := unknownKeys[key]
		if currentValue, present := current[key]; !unknown && present && currentValue == value {
			known[key] = value
		}
	}

	if len(known) > 0 {
		known[corev1.LabelMetadataName] = name
	}

	return known
}

// allowsPartialNamespaceLabels keeps CEL evaluation on the existing namespace
// context path. Partial labels only establish the outcomes of classic selectors.
func allowsPartialNamespaceLabels(policy kyvernov1.PolicyInterface) bool {
	spec := policy.GetSpec()
	if len(spec.GetMatchConditions()) > 0 {
		return false
	}

	return !slices.ContainsFunc(spec.Rules, func(rule kyvernov1.Rule) bool {
		return len(rule.CELPreconditions) > 0 ||
			(rule.Validation != nil && rule.Validation.CEL != nil)
	})
}

func matchNamespaceSelectors(match *kyvernov1.MatchResources) []*metav1.LabelSelector {
	if match == nil {
		return nil
	}

	selectors := []*metav1.LabelSelector{match.NamespaceSelector}
	for _, filter := range match.Any {
		selectors = append(selectors, filter.NamespaceSelector)
	}

	for _, filter := range match.All {
		selectors = append(selectors, filter.NamespaceSelector)
	}

	return selectors
}

func overrideNamespaceSelectors(
	overrides []kyvernov1.ValidationFailureActionOverride,
) []*metav1.LabelSelector {
	selectors := make([]*metav1.LabelSelector, 0, len(overrides))
	for _, override := range overrides {
		selectors = append(selectors, override.NamespaceSelector)
	}

	return selectors
}

// namespaceForMatching supplies only the label guaranteed by Kubernetes. It is
// not a rendered namespaceObject: expressions reading that object remain
// unsupported until its Namespace is present in the rendered source.
func namespaceForMatching(name string) *corev1.Namespace {
	return &corev1.Namespace{
		Name: name, Labels: map[string]string{corev1.LabelMetadataName: name},
	}
}
