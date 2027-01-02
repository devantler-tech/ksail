package kyvernopolicy

import (
	"context"
	"fmt"
	"slices"

	"github.com/devantler-tech/ksail/v7/pkg/client/kustomize"
	kyvernov1 "github.com/kyverno/kyverno/api/kyverno/v1"
	kyvernov2 "github.com/kyverno/kyverno/api/kyverno/v2"
	engineapi "github.com/kyverno/kyverno/pkg/engine/api"
	"github.com/kyverno/kyverno/pkg/engine/policycontext"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// MayMutateAdmission reports whether a modeled admission mutation may affect doc.
// A caller deciding whether its values are known must allow for unknown requesters
// and for earlier webhooks changing labels or annotations.
func (e *Engine) MayMutateAdmission(doc map[string]any) bool {
	resource := unstructured.Unstructured{Object: doc}

	return slices.ContainsFunc(e.mutating, func(policy kyvernov1.PolicyInterface) bool {
		return slices.ContainsFunc(policy.GetSpec().Rules, func(rule kyvernov1.Rule) bool {
			return rule.HasMutateStandard() && e.mayMatch(resource, policy, rule, nil, true)
		})
	})
}

// mutationState is what one object's mutations carry from policy to policy.
type mutationState struct {
	// admissionInfo is the requester, or nil when it is unknown.
	admissionInfo *kyvernov2.RequestInfo
	// uncertain is set once a mutation that may apply could not be evaluated. The
	// object may then differ from the cluster's, so a later rule whose result
	// depends on the object is reported instead of applied.
	uncertain bool
	// labelsUnknown is set when the keys a mutation may write cannot be bounded.
	labelsUnknown bool
	// unknownLabelKeys records bounded writes from omitted admission rules.
	unknownLabelKeys map[string]struct{}
	// failed holds the policies that were reported as failed. None of their
	// mutations are applied, so they are not evaluated in the second pass either.
	failed []kyvernov1.PolicyInterface
}

// leaveOut records the rules of policy that were reported instead of applied.
func (state *mutationState) leaveOut(policy kyvernov1.PolicyInterface, reported []Violation) {
	if len(reported) == 0 {
		return
	}

	state.uncertain = true
	if state.labelsUnknown {
		return
	}

	for _, rule := range policy.GetSpec().Rules {
		if !mayWriteLabels(rule) || !slices.ContainsFunc(reported, func(v Violation) bool {
			return v.Rule == rule.Name
		}) {
			continue
		}

		keys := fixedLabelKeys(rule)
		if keys == nil {
			state.labelsUnknown = true

			return
		}

		if state.unknownLabelKeys == nil {
			state.unknownLabelKeys = make(map[string]struct{})
		}

		for _, key := range keys {
			state.unknownLabelKeys[key] = struct{}{}
		}
	}
}

// fail records that none of policy's mutations are applied.
func (state *mutationState) fail(policy kyvernov1.PolicyInterface) {
	state.uncertain = true
	state.labelsUnknown = state.labelsUnknown ||
		slices.ContainsFunc(policy.GetSpec().Rules, func(rule kyvernov1.Rule) bool {
			return rule.HasMutateStandard() && mayWriteLabels(rule)
		})
	state.failed = append(state.failed, policy)
}

func (e *Engine) mutateAdmission(
	ctx context.Context,
	resource unstructured.Unstructured,
	state *mutationState,
) (unstructured.Unstructured, []Violation, error) {
	groups := mutationWebhookGroups(ctx, e.mutating)
	reinvokeBefore := 0

	var violations []Violation

	for index, policies := range groups {
		admitted, findings, err := e.evaluateMutationWebhook(ctx, resource, policies, state)
		if err != nil {
			return resource, nil, err
		}

		// An unevaluated mutation may have changed the object. A rule known
		// to be exempt cannot change it.
		if hasUnevaluatedMutation(findings) ||
			!apiequality.Semantic.DeepEqual(resource.Object, admitted.Object) {
			reinvokeBefore = index
		}

		resource = admitted

		violations = append(violations, findings...)
	}

	// Kyverno webhooks opt into IfNeeded. The API server makes one additional
	// pass over webhooks invoked before a later one changed the object.
	for _, policies := range groups[:reinvokeBefore] {
		admitted, findings, err := e.evaluateMutationWebhook(ctx, resource, policies, state)
		if err != nil {
			return resource, nil, err
		}

		resource = admitted

		violations = appendUnnamed(violations, findings)
	}

	// Kyverno starts background mutations from its validating webhook, so they are
	// matched against the object that all admission mutations produced.
	external, err := e.externalMutationWarnings(ctx, resource, state)
	if err != nil {
		return resource, nil, err
	}

	return resource, append(violations, external...), nil
}

func hasUnevaluatedMutation(findings []Violation) bool {
	return slices.ContainsFunc(findings, func(finding Violation) bool {
		return finding.ExemptedBy == ""
	})
}

// appendUnnamed adds the findings about rules that violations does not name yet.
func appendUnnamed(violations, findings []Violation) []Violation {
	for _, finding := range findings {
		named := slices.ContainsFunc(violations, func(earlier Violation) bool {
			return earlier.Policy == finding.Policy && earlier.Rule == finding.Rule
		})
		if !named {
			violations = append(violations, finding)
		}
	}

	return violations
}

func mutationWebhookGroups(
	ctx context.Context,
	policies []kyvernov1.PolicyInterface,
) [][]kyvernov1.PolicyInterface {
	if len(policies) == 0 {
		return nil
	}

	// Kyverno registers the shared Ignore and Fail webhooks first. Policies
	// with custom match conditions each run in a separate webhook.
	var (
		sharedIgnore, sharedFail       []kyvernov1.PolicyInterface
		dedicatedIgnore, dedicatedFail [][]kyvernov1.PolicyInterface
	)

	for _, policy := range policies {
		spec := policy.GetSpec()
		ignore := spec.GetFailurePolicy(ctx) == kyvernov1.Ignore
		dedicated := spec.CustomWebhookMatchConditions()

		switch {
		case dedicated && ignore:
			dedicatedIgnore = append(dedicatedIgnore, []kyvernov1.PolicyInterface{policy})
		case dedicated:
			dedicatedFail = append(dedicatedFail, []kyvernov1.PolicyInterface{policy})
		case ignore:
			sharedIgnore = append(sharedIgnore, policy)
		default:
			sharedFail = append(sharedFail, policy)
		}
	}

	groups := make([][]kyvernov1.PolicyInterface, 0, 2+len(dedicatedIgnore)+len(dedicatedFail))
	for _, shared := range [][]kyvernov1.PolicyInterface{sharedIgnore, sharedFail} {
		if len(shared) > 0 {
			groups = append(groups, shared)
		}
	}

	groups = append(groups, dedicatedIgnore...)

	return append(groups, dedicatedFail...)
}

func (e *Engine) evaluateMutationWebhook(
	ctx context.Context,
	resource unstructured.Unstructured,
	policies []kyvernov1.PolicyInterface,
	state *mutationState,
) (unstructured.Unstructured, []Violation, error) {
	var (
		requestContext *policycontext.PolicyContext
		violations     []Violation
	)

	for _, policy := range policies {
		if slices.Contains(state.failed, policy) {
			continue
		}

		policyContext, unsupported, err := e.mutationPolicyContext(
			ctx, resource, policy, state, requestContext,
		)
		if err != nil {
			return resource, nil, err
		}

		violations = append(violations, unsupported...)

		state.leaveOut(policy, unsupported)

		if policyContext == nil {
			continue
		}

		response, err := e.mutate(ctx, policyContext)
		if err != nil {
			return resource, nil, err
		}

		violations = append(violations, classicExemptions(policyName(policy), response)...)

		switch {
		case !response.IsSuccessful():
			// A mutation that fails offline may read something only the cluster has,
			// so none of its changes are known. It is reported and left out.
			violations = append(violations, mutationErrors(policy, response)...)
			state.fail(policy)
		case len(response.PatchedResource.Object) > 0:
			resource = response.PatchedResource
		}

		// The images context stays as it was at the start of the webhook, while
		// request.object follows the mutations.
		requestContext = policyContext

		err = requestContext.JSONContext().AddResource(resource.Object)
		if err != nil {
			return resource, nil, fmt.Errorf("update context for %s: %w", policyName(policy), err)
		}
	}

	return resource, violations, nil
}

// mutate applies one policy. Its strategic merge patches read the schema that a
// kustomize build replaces, so no build runs meanwhile.
func (e *Engine) mutate(
	ctx context.Context, policyContext *policycontext.PolicyContext,
) (engineapi.EngineResponse, error) {
	var response engineapi.EngineResponse

	err := kustomize.WithSchema(ctx, func() {
		response = e.engine.Mutate(ctx, policyContext.WithAdmissionOperation(true))
	})
	if err != nil {
		return response, fmt.Errorf("mutate: %w", err)
	}

	return response, nil
}

func mutationErrors(
	policy kyvernov1.PolicyInterface,
	response engineapi.EngineResponse,
) []Violation {
	var violations []Violation

	for i := range response.PolicyResponse.Rules {
		rule := &response.PolicyResponse.Rules[i]
		if rule.HasStatus(engineapi.RuleStatusFail, engineapi.RuleStatusError) {
			violations = append(violations, Violation{
				Policy:  policyName(policy),
				Rule:    rule.Name(),
				Message: "none of this policy's mutations are applied: " + rule.Message(),
				Error:   true,
			})
		}
	}

	return violations
}
