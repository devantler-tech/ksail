package kyvernopolicy

import (
	"context"
	"fmt"

	kyvernov1 "github.com/kyverno/kyverno/api/kyverno/v1"
	kyvernov2 "github.com/kyverno/kyverno/api/kyverno/v2"
	"github.com/kyverno/kyverno/pkg/admissionpolicy"
	"github.com/kyverno/kyverno/pkg/autogen"
	"github.com/kyverno/kyverno/pkg/engine/policycontext"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apiserver/pkg/admission"
	"k8s.io/apiserver/pkg/admission/plugin/cel"
	"k8s.io/apiserver/pkg/admission/plugin/webhook/matchconditions"
)

const (
	kindMutatingPolicy           = "MutatingPolicy"
	kindNamespacedMutatingPolicy = "NamespacedMutatingPolicy"
)

// UnsupportedMutatingPolicy reports a CEL-based mutating policy document. Its
// mutations are not applied, so results for the documents it matches may differ
// from what the cluster admits.
func UnsupportedMutatingPolicy(doc map[string]any) (Violation, bool) {
	apiVersion, _ := doc["apiVersion"].(string)
	kind, _ := doc["kind"].(string)

	groupVersion, err := schema.ParseGroupVersion(apiVersion)
	if err != nil || groupVersion.Group != "policies.kyverno.io" ||
		(kind != kindMutatingPolicy && kind != kindNamespacedMutatingPolicy) {
		return Violation{}, false
	}

	object := unstructured.Unstructured{Object: doc}

	name := object.GetName()
	if kind == kindNamespacedMutatingPolicy {
		name = object.GetNamespace() + "/" + name
	}

	return Violation{
		Policy:      name,
		Message:     kind + " mutations are not applied offline",
		Unsupported: true,
	}, true
}

// AdmitNamespaces applies the policies' mutations to the Namespaces among docs
// and matches namespaceSelectors against the result, as a cluster matches the
// stored Namespace and not the one in Git. It returns docs with those Namespaces
// replaced. Each Namespace is admitted without a requester, so a mutation that
// depends on who applies the Namespace does not reach its labels here.
func (e *Engine) AdmitNamespaces(
	ctx context.Context,
	docs []map[string]any,
) ([]map[string]any, error) {
	admitted := make([]map[string]any, len(docs))

	for index, doc := range docs {
		admitted[index] = doc

		if _, ok := NamespaceDocumentName(doc); !ok || len(e.mutating) == 0 {
			continue
		}

		resource, _, err := e.mutateAdmission(ctx, unstructured.Unstructured{Object: doc}, nil)
		if err != nil {
			return nil, err
		}

		admitted[index] = resource.Object
	}

	e.namespaces = namespaceLister(admitted)

	return admitted, nil
}

// withoutUnloadableContext removes the mutate rules that read context this
// offline run cannot load, and reports each one that may match resource.
// Kyverno skips such an entry without an error, so evaluating the rule would
// apply a made-up default, skip the mutation silently, or fail on a variable the
// cluster can resolve. It returns nil when no mutate rule is left.
func (e *Engine) withoutUnloadableContext(
	resource unstructured.Unstructured,
	policy kyvernov1.PolicyInterface,
	requestInfo kyvernov2.RequestInfo,
) (kyvernov1.PolicyInterface, []Violation) {
	var (
		kept        []kyvernov1.Rule
		unsupported []Violation
	)

	applyOne := policy.GetSpec().GetApplyRules() == kyvernov1.ApplyOne
	metadataMayChange := false

	for _, rule := range autogen.Default.ComputeRules(policy, resource.GetKind()) {
		if !rule.HasMutateStandard() || !matchesWithoutUnknownSelectors(
			resource, policy, rule, requestInfo, metadataMayChange,
		) {
			continue
		}

		// An earlier rule can make a later label or annotation selector match.
		metadataMayChange = !applyOne

		reason := e.unloadableContext(rule)
		if reason == "" && applyOne && len(unsupported) > 0 {
			reason = "an earlier rule cannot be evaluated offline and this policy sets " +
				"applyRules: One, so whether this rule runs is unknown"
		}

		if reason == "" {
			kept = append(kept, rule)

			continue
		}

		unsupported = append(unsupported, Violation{
			Policy: policyName(policy), Rule: rule.Name, Message: reason, Unsupported: true,
		})
	}

	switch {
	case len(unsupported) == 0:
		return policy, nil
	case len(kept) == 0:
		return nil, unsupported
	}

	remaining := policyWithAutogenDisabled(policy)
	remaining.GetSpec().Rules = kept

	return remaining, unsupported
}

// unloadableContext explains which context entry of rule cannot be loaded
// offline, or returns an empty string when all of them can.
func (e *Engine) unloadableContext(rule kyvernov1.Rule) string {
	entries := append([]kyvernov1.ContextEntry(nil), rule.Context...)

	pending := rule.Mutation.ForEachMutation
	for len(pending) > 0 {
		current := pending[0]
		pending = pending[1:]

		entries = append(entries, current.Context...)

		if nested := current.GetForEachMutation(); len(nested) > 0 {
			pending = append(pending, nested...)
		}
	}

	for _, entry := range entries {
		source := ""

		switch {
		case entry.ConfigMap != nil:
			source = "a ConfigMap"
		case entry.APICall != nil && !e.apiCallFixtures:
			source = "an API call"
		case entry.GlobalReference != nil:
			source = "a global context entry"
		case entry.ImageRegistry != nil:
			source = "an image registry"
		}

		if source != "" {
			return fmt.Sprintf(
				"context entry %q reads %s, which cannot be loaded offline, "+
					"so its mutation is not applied",
				entry.Name, source,
			)
		}
	}

	return ""
}

// mutationPolicyContext returns the context for evaluating the mutations of policy
// that can be evaluated offline, or nil when there are none. It reports the rest.
func (e *Engine) mutationPolicyContext(
	ctx context.Context,
	resource unstructured.Unstructured,
	policy kyvernov1.PolicyInterface,
	admissionInfo *kyvernov2.RequestInfo,
	requestContext *policycontext.PolicyContext,
) (*policycontext.PolicyContext, []Violation, error) {
	offline, unsupported, err := e.offlineMutations(ctx, resource, policy, admissionInfo)
	if err != nil || offline == nil {
		return nil, unsupported, err
	}

	policyContext, unknown, err := e.admissionPolicyContext(
		resource, offline, admissionInfo, mutationPhase, requestContext,
	)

	return policyContext, append(unsupported, unknown...), err
}

// offlineMutations returns the part of policy whose mutations can be evaluated
// offline, or nil when there is none, and reports the rest by name.
func (e *Engine) offlineMutations(
	ctx context.Context,
	resource unstructured.Unstructured,
	policy kyvernov1.PolicyInterface,
	admissionInfo *kyvernov2.RequestInfo,
) (kyvernov1.PolicyInterface, []Violation, error) {
	requestInfo := requesterOf(admissionInfo)

	condition, err := e.matchConditions(ctx, resource, policy, admissionInfo)
	if err != nil {
		return nil, nil, err
	}

	if condition.unknown != "" {
		return nil, ruleWarnings(
			resource, policy, requestInfo,
			"this policy's matchConditions cannot be evaluated offline, "+
				"so its mutation is not applied: "+condition.unknown,
			(*kyvernov1.Rule).HasMutateStandard,
		), nil
	}

	if !condition.matches {
		return nil, nil, nil
	}

	offline, unsupported := e.withoutUnloadableContext(resource, policy, requestInfo)

	return offline, unsupported, nil
}

func requesterOf(admissionInfo *kyvernov2.RequestInfo) kyvernov2.RequestInfo {
	if admissionInfo == nil {
		return kyvernov2.RequestInfo{}
	}

	return *admissionInfo
}

// conditionResult is the outcome of a policy's match conditions. When they cannot be
// evaluated, unknown says why.
type conditionResult struct {
	matches bool
	unknown string
}

func errorText(err error) string {
	if err == nil {
		return ""
	}

	return err.Error()
}

// matchConditions evaluates the policy's webhook match conditions the way
// Kyverno does. Kyverno discards an evaluation error and treats the policy as not
// matching, so its text is kept in the result for the caller to report.
func (e *Engine) matchConditions(
	ctx context.Context,
	resource unstructured.Unstructured,
	policy kyvernov1.PolicyInterface,
	admissionInfo *kyvernov2.RequestInfo,
) (conditionResult, error) {
	conditions := policy.GetSpec().GetMatchConditions()
	if len(conditions) == 0 {
		return conditionResult{matches: true}, nil
	}

	policyContext, err := policycontext.NewPolicyContext(
		e.jp, resource, kyvernov1.Create, admissionInfo, e.config,
	)
	if err != nil {
		return conditionResult{}, fmt.Errorf(
			"build match condition context for %s: %w", policyName(policy), err,
		)
	}

	gvk, subresource := policyContext.ResourceKind()
	created := policyContext.NewResource()
	created.SetGroupVersionKind(gvk)

	previous := policyContext.OldResource()
	previous.SetGroupVersionKind(gvk)

	user := admissionpolicy.NewUser(policyContext.AdmissionInfo().AdmissionUserInfo)
	attributes := admission.NewAttributesRecord(
		created.DeepCopyObject(), previous.DeepCopyObject(), gvk,
		created.GetNamespace(), created.GetName(),
		schema.GroupVersionResource(policyContext.RequestResource()), subresource,
		admission.Operation(policyContext.Operation()), nil, false, &user,
	)

	scheme := runtime.NewScheme()
	scheme.AddKnownTypes(gvk.GroupVersion())

	versioned, err := admission.NewVersionedAttributes(
		attributes, attributes.GetKind(), admission.NewObjectInterfacesFromScheme(scheme),
	)
	if err != nil {
		return conditionResult{}, fmt.Errorf("prepare match condition input: %w", err)
	}

	compiler, err := admissionpolicy.NewCompiler(conditions, nil)
	if err != nil {
		return conditionResult{}, fmt.Errorf(
			"compile match conditions for %s: %w", policyName(policy), err,
		)
	}

	filter := compiler.CompileMatchConditions(cel.OptionalVariableDeclarations{})
	result := matchconditions.NewMatcher(filter, nil, policy.GetKind(), "", policy.GetName()).
		Match(ctx, versioned, nil, nil)

	return conditionResult{matches: result.Matches, unknown: errorText(result.Error)}, nil
}

// ruleWarnings reports each rule of policy that selected accepts and that may
// match resource as not evaluable offline.
func ruleWarnings(
	resource unstructured.Unstructured,
	policy kyvernov1.PolicyInterface,
	requestInfo kyvernov2.RequestInfo,
	message string,
	selected func(*kyvernov1.Rule) bool,
) []Violation {
	var warnings []Violation

	for _, rule := range autogen.Default.ComputeRules(policy, resource.GetKind()) {
		if selected(&rule) && broadMatch(resource, policy, rule, requestInfo) {
			warnings = append(warnings, Violation{
				Policy: policyName(policy), Rule: rule.Name, Message: message, Unsupported: true,
			})
		}
	}

	return warnings
}

// externalMutationWarnings names the applicable mutations that need a live
// cluster or a registry: changes to other, existing objects, and image tags
// rewritten to digests.
func (e *Engine) externalMutationWarnings(
	ctx context.Context,
	resource unstructured.Unstructured,
	admissionInfo *kyvernov2.RequestInfo,
) ([]Violation, error) {
	requestInfo := requesterOf(admissionInfo)

	var warnings []Violation

	for _, policy := range e.external {
		condition, err := e.matchConditions(ctx, resource, policy, admissionInfo)
		if err != nil {
			return nil, err
		}

		if !condition.matches && condition.unknown == "" {
			continue
		}

		warnings = append(warnings, ruleWarnings(
			resource, policy, requestInfo,
			"background mutation requires access to existing cluster resources",
			(*kyvernov1.Rule).HasMutateExisting,
		)...)
		warnings = append(warnings, ruleWarnings(
			resource, policy, requestInfo,
			"replacing image tags with digests requires access to the image registry",
			mutatesImageDigest,
		)...)
	}

	return warnings, nil
}

func mutatesImageDigest(rule *kyvernov1.Rule) bool {
	for _, verification := range rule.VerifyImages {
		if verification.MutateDigest {
			return true
		}
	}

	return false
}

func hasExternalMutation(policy kyvernov1.PolicyInterface) bool {
	for _, rule := range policy.GetSpec().Rules {
		if rule.HasMutateExisting() || mutatesImageDigest(&rule) {
			return true
		}
	}

	return false
}
