package kyvernopolicy

import (
	"encoding/json"
	"regexp"
	"slices"
	"strings"

	policieskyvernoio "github.com/kyverno/api/api/policies.kyverno.io"
	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	kyvernov1 "github.com/kyverno/kyverno/api/kyverno/v1"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/yaml"
)

const (
	metadataField = "metadata"
	labelText     = "label"
)

// computedPatchPath finds a CEL JSON patch path that is not a fixed text.
var computedPatchPath = regexp.MustCompile(`\bpath\s*:\s*[^"'\s]`)

// unknownLabelWrite reports whether one of the rules that unsupported names may write
// labels. Such a rule was not applied, so the labels of the object are unknown, while a
// rule that only writes other fields leaves them known.
func unknownLabelWrite(policy kyvernov1.PolicyInterface, unsupported []Violation) bool {
	return slices.ContainsFunc(policy.GetSpec().Rules, func(rule kyvernov1.Rule) bool {
		return mayWriteLabels(rule) && slices.ContainsFunc(unsupported, func(v Violation) bool {
			return v.Rule == rule.Name
		})
	})
}

// mayWriteLabels reports whether rule's mutation can change the labels of an object. A
// patch that only writes fixed fields other than the labels cannot.
func mayWriteLabels(rule kyvernov1.Rule) bool {
	if !rule.HasMutateStandard() {
		return false
	}

	encoded, err := ruleText(rule.Mutation)
	if err != nil || strings.Contains(strings.ToLower(encoded), labelText) {
		return true
	}

	if mergeMayWriteLabels(rule.Mutation.GetPatchStrategicMerge()) ||
		jsonPatchMayWriteLabels(rule.Mutation.PatchesJSON6902) {
		return true
	}

	pending := slices.Clone(rule.Mutation.ForEachMutation)
	for len(pending) > 0 {
		current := pending[0]
		pending = append(pending[1:], current.GetForEachMutation()...)

		if mergeMayWriteLabels(current.GetPatchStrategicMerge()) ||
			jsonPatchMayWriteLabels(current.PatchesJSON6902) {
			return true
		}
	}

	return false
}

// mergeMayWriteLabels reports whether a strategic merge patch that does not mention
// labels can still change them: a variable supplies the field, or a directive replaces
// the object or its metadata.
func mergeMayWriteLabels(patch any) bool {
	if patch == nil {
		return false
	}

	fields, isMap := patch.(map[string]any)
	if !isMap || variableOrDirective(fields) {
		return true
	}

	for key, value := range fields {
		// An anchor such as +(metadata) names the field in parentheses.
		if !strings.Contains(key, metadataField) {
			continue
		}

		nested, isMap := value.(map[string]any)
		if !isMap || variableOrDirective(nested) {
			return true
		}
	}

	return false
}

func variableOrDirective(fields map[string]any) bool {
	for key := range fields {
		if strings.Contains(key, "{{") || strings.HasPrefix(key, "$") {
			return true
		}
	}

	return false
}

// jsonPatchMayWriteLabels reports whether a JSON patch that does not mention labels can
// still change them: a variable supplies a path, or an operation writes the object or
// its metadata as a whole.
func jsonPatchMayWriteLabels(patch string) bool {
	if patch == "" {
		return false
	}

	var operations []struct {
		Path string `json:"path"`
	}

	err := yaml.Unmarshal([]byte(patch), &operations)
	if err != nil {
		return true
	}

	for _, operation := range operations {
		if strings.Contains(operation.Path, "{{") ||
			slices.Contains([]string{"", "/", "/metadata"}, operation.Path) {
			return true
		}
	}

	return false
}

// unappliedLabelWrite reports whether a policies.kyverno.io mutating policy, which is
// not applied offline, may change the labels of the named Namespace.
func (e *Engine) unappliedLabelWrite(namespace string) bool {
	return slices.ContainsFunc(e.unapplied, func(doc map[string]any) bool {
		return mutatingPolicyMayLabel(doc, namespace)
	})
}

// IsClusterMutatingPolicy reports whether doc is a policies.kyverno.io MutatingPolicy. It
// governs every Namespace, while a NamespacedMutatingPolicy cannot select a Namespace.
func IsClusterMutatingPolicy(doc map[string]any) bool {
	apiVersion, _ := doc["apiVersion"].(string)

	return doc["kind"] == "MutatingPolicy" && strings.HasPrefix(apiVersion, "policies.kyverno.io/")
}

func mutatingPolicyMayLabel(doc map[string]any, namespace string) bool {
	if !IsClusterMutatingPolicy(doc) {
		return false
	}

	var policy struct {
		Spec policiesv1beta1.MutatingPolicySpec `json:"spec"`
	}

	err := runtime.DefaultUnstructuredConverter.FromUnstructured(doc, &policy)
	if err != nil {
		return true
	}

	spec := policy.Spec
	if !spec.AdmissionEnabled() ||
		spec.EvaluationMode() == policieskyvernoio.EvaluationModeJSON ||
		!selectsNamespace(spec.MatchConstraints, namespace) {
		return false
	}

	encoded, err := json.Marshal([]any{spec.Mutations, spec.Variables})
	if err != nil {
		return true
	}

	text := strings.ReplaceAll(string(encoded), `\"`, `"`)

	return strings.Contains(strings.ToLower(text), labelText) ||
		computedPatchPath.MatchString(text)
}

// selectsNamespace reports whether the resource rules of constraints select the creation
// or an update of the named Namespace. Its selectors and conditions are not evaluated, so
// they may still leave the Namespace out.
func selectsNamespace(constraints *admissionregistrationv1.MatchResources, name string) bool {
	if constraints == nil {
		return false
	}

	selected := func(
		rules []admissionregistrationv1.NamedRuleWithOperations,
		operation admissionregistrationv1.OperationType,
	) bool {
		return slices.ContainsFunc(
			rules, func(rule admissionregistrationv1.NamedRuleWithOperations) bool {
				return containsAny(rule.Operations, operation, "*") &&
					containsAny(rule.APIGroups, "", "*") &&
					containsAny(rule.APIVersions, "v1", "*") &&
					containsAny(rule.Resources, "namespaces", "*", "*/*") &&
					(len(rule.ResourceNames) == 0 || slices.Contains(rule.ResourceNames, name))
			},
		)
	}

	return slices.ContainsFunc(
		[]admissionregistrationv1.OperationType{
			admissionregistrationv1.Create, admissionregistrationv1.Update,
		},
		func(operation admissionregistrationv1.OperationType) bool {
			return selected(constraints.ResourceRules, operation) &&
				!selected(constraints.ExcludeResourceRules, operation)
		},
	)
}

func containsAny[T comparable](values []T, wanted ...T) bool {
	return slices.ContainsFunc(values, func(value T) bool {
		return slices.Contains(wanted, value)
	})
}
