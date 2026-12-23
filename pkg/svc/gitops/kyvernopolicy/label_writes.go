package kyvernopolicy

import (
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
	labelsField   = "labels"
)

// Parts of a CEL expression that builds a patch.
var (
	// celPatchPath finds each path of a JSON patch, and fixedCELPatchPath those that are
	// one plain text, which it captures.
	celPatchPath      = regexp.MustCompile(`\b(?:path|from)\s*:`)
	fixedCELPatchPath = regexp.MustCompile(
		`\b(?:path|from)\s*:\s*(?:"([^"\\]*)"|'([^'\\]*)')\s*[,}]`,
	)
	// celLabels finds the labels field of an object that the expression builds.
	celLabels = regexp.MustCompile(`\blabels\s*:`)
	// celText finds the plain texts of an expression.
	celText = regexp.MustCompile(`"[^"]*"|'[^']*'`)
)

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

// mergeMayWriteLabels reports whether a strategic merge patch can change labels: it has
// them, a variable supplies the field, or a directive replaces the object or its metadata.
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
		if !isMap || variableOrDirective(nested) || hasLabels(nested) {
			return true
		}
	}

	return false
}

func hasLabels(metadata map[string]any) bool {
	for key := range metadata {
		if strings.Contains(key, labelsField) {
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

// jsonPatchMayWriteLabels reports whether a JSON patch can change labels: an operation
// writes them, the metadata or the object, or a variable supplies the path. A move also
// changes the place it moves from.
func jsonPatchMayWriteLabels(patch string) bool {
	if patch == "" {
		return false
	}

	var operations []struct {
		Path string `json:"path"`
		From string `json:"from"`
	}

	err := yaml.Unmarshal([]byte(patch), &operations)
	if err != nil {
		return true
	}

	for _, operation := range operations {
		if pathMayHoldLabels(operation.Path) ||
			(operation.From != "" && pathMayHoldLabels(operation.From)) {
			return true
		}
	}

	return false
}

// pathMayHoldLabels reports whether the JSON patch path is, holds or is in the labels of
// an object, or is not known because it has a variable.
func pathMayHoldLabels(path string) bool {
	return strings.Contains(path, "{{") ||
		slices.Contains([]string{"", "/", "/metadata", "/metadata/labels"}, path) ||
		strings.HasPrefix(path, "/metadata/labels/")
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

	var expressions []string

	for _, variable := range spec.Variables {
		expressions = append(expressions, variable.Expression)
	}

	for _, mutation := range spec.Mutations {
		if mutation.ApplyConfiguration != nil {
			expressions = append(expressions, mutation.ApplyConfiguration.Expression)
		}

		if mutation.JSONPatch != nil {
			expressions = append(expressions, mutation.JSONPatch.Expression)
		}
	}

	return slices.ContainsFunc(expressions, celMayWriteLabels)
}

// celMayWriteLabels reports whether a CEL expression may build a patch that changes
// labels. A patch path that is not one plain text is unknown, so it may.
func celMayWriteLabels(expression string) bool {
	fixed := fixedCELPatchPath.FindAllStringSubmatch(expression, -1)
	if len(fixed) != len(celPatchPath.FindAllString(expression, -1)) {
		return true
	}

	for _, path := range fixed {
		if pathMayHoldLabels(path[1] + path[2]) {
			return true
		}
	}

	// An escape or a triple quote can move the end of a text, so those are searched too.
	if !strings.Contains(expression, `\`) &&
		!strings.Contains(expression, `"""`) && !strings.Contains(expression, "'''") {
		expression = celText.ReplaceAllString(expression, "")
	}

	return celLabels.MatchString(expression)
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
