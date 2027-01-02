package kyvernopolicy

import (
	"slices"
	"strings"

	"cel.dev/cel-go/cel"
	celast "cel.dev/cel-go/common/ast"
	"cel.dev/cel-go/common/operators"
	policieskyvernoio "github.com/kyverno/api/api/policies.kyverno.io"
	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	kyvernov1 "github.com/kyverno/kyverno/api/kyverno/v1"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apiserver/pkg/admission"
	"k8s.io/apiserver/pkg/admission/plugin/webhook/predicates/rules"
	"sigs.k8s.io/yaml"
)

const (
	metadataField = "metadata"
	labelsField   = "labels"
	labelsPath    = "/metadata/labels"

	// The types that a CEL expression builds patches from.
	celPatchType  = "JSONPatch"
	celObjectType = "Object"
)

// unknownLabelWrite reports whether one of the rules that unsupported names may write
// labels. Such a rule was not applied, so the labels of the object are unknown, while a
// rule that only writes other fields leaves them known.
func unknownLabelWrite(policy kyvernov1.PolicyInterface, unsupported []Violation) bool {
	return slices.ContainsFunc(policy.GetSpec().Rules, func(rule kyvernov1.Rule) bool {
		if rule.HasMutateExisting() && !existingMutationMayLabel(rule) {
			return false
		}

		return mayWriteLabels(rule) && slices.ContainsFunc(unsupported, func(v Violation) bool {
			return v.Rule == rule.Name
		})
	})
}

// fixedLabelKeys returns the keys written by a plain strategic merge into
// metadata.labels. A nil result leaves the write opaque.
func fixedLabelKeys(rule kyvernov1.Rule) []string {
	mutation := rule.Mutation
	if rule.HasMutateExisting() || mutation.PatchesJSON6902 != "" ||
		len(mutation.ForEachMutation) != 0 {
		return nil
	}

	patch, _ := mutation.GetPatchStrategicMerge().(map[string]any)
	metadata, _ := patch[metadataField].(map[string]any)
	labels, _ := metadata[labelsField].(map[string]any)

	if len(patch) != 1 || len(metadata) != 1 || len(labels) == 0 {
		return nil
	}

	keys := make([]string, 0, len(labels))
	for key, value := range labels {
		if _, isString := value.(string); !isString || len(validation.IsQualifiedName(key)) > 0 {
			return nil
		}

		keys = append(keys, key)
	}

	return keys
}

// mayWriteLabels reports whether rule's mutation can change the labels of an object. A
// patch that only writes fixed fields other than the labels cannot.
func mayWriteLabels(rule kyvernov1.Rule) bool {
	if !rule.HasMutate() {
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
// writes them, the metadata or the object, or a variable may supply such a path. A move
// also changes the place it moves from.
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
		if templateMayHoldLabels(operation.Path) ||
			(operation.From != "" && templateMayHoldLabels(operation.From)) {
			return true
		}
	}

	return false
}

// templateMayHoldLabels is pathMayHoldLabels for a path that can have Kyverno variables
// and references, which are known only from their first character on.
func templateMayHoldLabels(path string) bool {
	fixed, _, computed := strings.Cut(strings.ReplaceAll(path, "$(", "{{"), "{{")

	return pathMayHoldLabels(fixed, !computed)
}

// pathMayHoldLabels reports whether a JSON patch path is, holds or is in the labels of an
// object. When the path is not complete it only starts with path, and the answer covers
// every way it can go on: "/metadata/annotations/" never leads to the labels.
func pathMayHoldLabels(path string, complete bool) bool {
	if path == labelsPath || strings.HasPrefix(path, labelsPath+"/") {
		return true
	}

	if complete {
		return slices.Contains([]string{"", "/", "/metadata"}, path)
	}

	return strings.HasPrefix(labelsPath, path)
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

	parser, err := newIdentifierParser()
	if err != nil {
		return true
	}

	return slices.ContainsFunc(patchExpressions(spec), func(expression string) bool {
		return celMayWriteLabels(parser, expression)
	})
}

// patchExpressions returns the CEL expressions that build the patches of a policy.
func patchExpressions(spec policiesv1beta1.MutatingPolicySpec) []string {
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

	return expressions
}

// celMayWriteLabels reports whether a CEL expression may build a patch that changes
// labels. One that does not parse is unknown, so it may.
func celMayWriteLabels(parser *cel.Env, expression string) bool {
	parsed, issues := parser.Parse(expression)
	if issues != nil && issues.Err() != nil {
		return true
	}

	writes := false

	celast.PreOrderVisit(parsed.NativeRep().Expr(), celast.NewExprVisitor(func(expr celast.Expr) {
		if expr.Kind() != celast.StructKind {
			return
		}

		object := expr.AsStruct()
		if celTypeName(object) == celPatchType {
			writes = writes || celPatchMayWriteLabels(object)
		} else {
			writes = writes || celObjectMayWriteLabels(object)
		}
	}))

	return writes
}

// celTypeName returns the type of object without the leading dot that names the root scope.
func celTypeName(object celast.StructExpr) string {
	return strings.TrimPrefix(object.TypeName(), ".")
}

// celPatchMayWriteLabels reports whether a JSON patch operation is on labels, or on a path
// that is not known.
func celPatchMayWriteLabels(operation celast.StructExpr) bool {
	hasPath := false

	for _, entry := range operation.Fields() {
		field := entry.AsStructField()
		if field.Name() != "path" && field.Name() != "from" {
			continue
		}

		hasPath = hasPath || field.Name() == "path"

		if pathMayHoldLabels(leadingText(field.Value())) {
			return true
		}
	}

	return !hasPath
}

// celObjectMayWriteLabels reports whether a part of an apply configuration has labels, or
// takes the metadata from elsewhere.
func celObjectMayWriteLabels(object celast.StructExpr) bool {
	return slices.ContainsFunc(object.Fields(), func(entry celast.EntryExpr) bool {
		field := entry.AsStructField()

		return field.Name() == labelsField ||
			(celTypeName(object) == celObjectType && field.Name() == metadataField &&
				field.Value().Kind() != celast.StructKind)
	})
}

// leadingText returns the fixed text that the value of expr starts with, and whether that
// is all of it.
func leadingText(expr celast.Expr) (string, bool) {
	if expr.Kind() == celast.LiteralKind {
		text, isText := expr.AsLiteral().Value().(string)

		return text, isText
	}

	if expr.Kind() != celast.CallKind || expr.AsCall().FunctionName() != operators.Add {
		return "", false
	}

	var text strings.Builder

	for _, arg := range expr.AsCall().Args() {
		part, complete := leadingText(arg)
		text.WriteString(part)

		if !complete {
			return text.String(), false
		}
	}

	return text.String(), true
}

// selectsNamespace reports whether the resource rules of constraints select the creation
// of the named Namespace, which is the request that offline validation simulates. Its
// selectors and conditions are not evaluated, so they may still leave the Namespace out.
func selectsNamespace(constraints *admissionregistrationv1.MatchResources, name string) bool {
	if constraints == nil {
		return false
	}

	request := admission.NewAttributesRecord(
		nil, nil, corev1.SchemeGroupVersion.WithKind(kindNamespace), name, name,
		corev1.SchemeGroupVersion.WithResource("namespaces"), "", admission.Create, nil, false, nil,
	)
	selected := func(named []admissionregistrationv1.NamedRuleWithOperations) bool {
		return slices.ContainsFunc(
			named, func(rule admissionregistrationv1.NamedRuleWithOperations) bool {
				matcher := rules.Matcher{Rule: rule.RuleWithOperations, Attr: request}

				return matcher.Matches() &&
					(len(rule.ResourceNames) == 0 || slices.Contains(rule.ResourceNames, name))
			},
		)
	}

	return selected(constraints.ResourceRules) && !selected(constraints.ExcludeResourceRules)
}

// existingMutationMayLabel reports whether rule changes existing objects and may write the
// labels of a Namespace among them. Which Namespace a target selects is not evaluated.
func existingMutationMayLabel(rule kyvernov1.Rule) bool {
	return rule.HasMutateExisting() && mayWriteLabels(rule) &&
		slices.ContainsFunc(
			rule.Mutation.Targets, func(target kyvernov1.TargetResourceSpec) bool {
				return target.Kind == "" || strings.ContainsAny(target.Kind, "*?{$") ||
					target.Kind == kindNamespace || strings.HasSuffix(target.Kind, "/"+kindNamespace)
			},
		)
}
