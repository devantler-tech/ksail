package kyvernopolicy

import (
	"context"
	"fmt"
	"slices"

	kyvernov1 "github.com/kyverno/kyverno/api/kyverno/v1"
	kyvernov2 "github.com/kyverno/kyverno/api/kyverno/v2"
	"github.com/kyverno/kyverno/pkg/autogen"
	engineapi "github.com/kyverno/kyverno/pkg/engine/api"
	"github.com/kyverno/kyverno/pkg/engine/mutate/patch"
	"github.com/kyverno/kyverno/pkg/engine/policycontext"
	engineutils "github.com/kyverno/kyverno/pkg/engine/utils"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func (e *Engine) mutateAdmission(
	ctx context.Context,
	resource unstructured.Unstructured,
	admissionInfo *kyvernov2.RequestInfo,
) (unstructured.Unstructured, []Violation, error) {
	groups := mutationWebhookGroups(ctx, e.mutating)
	reinvokeBefore := 0

	var violations []Violation

	for index, policies := range groups {
		admitted, findings, err := e.evaluateMutationWebhook(ctx, resource, policies, admissionInfo)
		if err != nil {
			return resource, nil, err
		}

		if !apiequality.Semantic.DeepEqual(resource.Object, admitted.Object) {
			reinvokeBefore = index
		}

		resource = admitted

		violations = append(violations, findings...)
	}

	// Kyverno webhooks opt into IfNeeded. The API server makes one additional
	// pass over webhooks invoked before a later one changed the object.
	for _, policies := range groups[:reinvokeBefore] {
		admitted, findings, err := e.evaluateMutationWebhook(ctx, resource, policies, admissionInfo)
		if err != nil {
			return resource, nil, err
		}

		resource = admitted

		for _, finding := range findings {
			if !slices.Contains(violations, finding) {
				violations = append(violations, finding)
			}
		}
	}

	return resource, violations, nil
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
	admissionInfo *kyvernov2.RequestInfo,
) (unstructured.Unstructured, []Violation, error) {
	var (
		evaluated        = resource
		requestContext   *policycontext.PolicyContext
		violations       []Violation
		admissionPatches [][]byte
	)

	for _, policy := range policies {
		if policy.GetSpec().HasMutateExisting() {
			violations = append(
				violations, existingObjectWarnings(evaluated, policy, admissionInfo)...,
			)
		}

		if !policy.GetSpec().HasMutateStandard() {
			continue
		}

		policyContext, unsupported, err := e.admissionPolicyContext(
			evaluated, policy, admissionInfo, mutationPhase, requestContext,
		)
		if err != nil {
			return resource, nil, err
		}

		violations = append(violations, unsupported...)

		if policyContext == nil {
			continue
		}

		response := e.engine.Mutate(ctx, policyContext.WithAdmissionOperation(true))
		if response.IsSuccessful() {
			patches := patch.ConvertPatches(response.GetPatches()...)
			admissionPatches = append(admissionPatches, patches...)
		} else {
			violations = append(violations, mutationErrors(ctx, policy, response)...)

			if policy.GetSpec().GetFailurePolicy(ctx) == kyvernov1.Fail {
				return resource, violations, nil
			}
		}

		// Within this webhook, even an ignored partial mutation changes
		// request.object. The images context is from the start of the webhook.
		evaluated = response.PatchedResource
		requestContext = policyContext

		err = requestContext.JSONContext().AddResource(evaluated.Object)
		if err != nil {
			return resource, nil, fmt.Errorf("update context for %s: %w", policyName(policy), err)
		}
	}

	resource, err := applyAdmissionPatches(resource, admissionPatches)

	return resource, violations, err
}

func applyAdmissionPatches(
	resource unstructured.Unstructured, patches [][]byte,
) (unstructured.Unstructured, error) {
	if len(patches) == 0 {
		return resource, nil
	}

	raw, err := resource.MarshalJSON()
	if err != nil {
		return resource, fmt.Errorf("encode document for Kyverno admission patches: %w", err)
	}

	admitted, err := engineutils.ApplyPatches(raw, patches)
	if err != nil {
		return resource, fmt.Errorf("apply Kyverno admission patches: %w", err)
	}

	var result unstructured.Unstructured

	err = result.UnmarshalJSON(admitted)
	if err != nil {
		return resource, fmt.Errorf("decode document after Kyverno admission patches: %w", err)
	}

	return result, nil
}

// The engine skips mutate-existing rules at admission. Report applicable
// triggers without evaluating their background work or applying patches.
func existingObjectWarnings(
	resource unstructured.Unstructured,
	policy kyvernov1.PolicyInterface,
	admissionInfo *kyvernov2.RequestInfo,
) []Violation {
	var requestInfo kyvernov2.RequestInfo
	if admissionInfo != nil {
		requestInfo = *admissionInfo
	}

	var warnings []Violation

	for _, rule := range autogen.Default.ComputeRules(policy, resource.GetKind()) {
		if rule.HasMutateExisting() && broadMatch(resource, policy, rule, requestInfo) {
			warnings = append(warnings, Violation{
				Policy:      policyName(policy),
				Rule:        rule.Name,
				Message:     "background mutation requires access to existing cluster resources",
				Unsupported: true,
			})
		}
	}

	return warnings
}

func mutationErrors(
	ctx context.Context,
	policy kyvernov1.PolicyInterface,
	response engineapi.EngineResponse,
) []Violation {
	blocking := policy.GetSpec().GetFailurePolicy(ctx) == kyvernov1.Fail

	var violations []Violation

	for i := range response.PolicyResponse.Rules {
		rule := &response.PolicyResponse.Rules[i]
		if rule.HasStatus(engineapi.RuleStatusFail, engineapi.RuleStatusError) {
			violations = append(violations, Violation{
				Policy:   policyName(policy),
				Rule:     rule.Name(),
				Message:  rule.Message(),
				Error:    true,
				Blocking: blocking,
			})
		}
	}

	return violations
}
