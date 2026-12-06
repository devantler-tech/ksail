package kyvernopolicy

import (
	"context"

	kyvernov1 "github.com/kyverno/kyverno/api/kyverno/v1"
	kyvernov2 "github.com/kyverno/kyverno/api/kyverno/v2"
	"github.com/kyverno/kyverno/pkg/autogen"
	engineapi "github.com/kyverno/kyverno/pkg/engine/api"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func (e *Engine) mutateAdmission(
	ctx context.Context,
	resource unstructured.Unstructured,
	admissionInfo *kyvernov2.RequestInfo,
) (unstructured.Unstructured, []Violation, error) {
	var violations []Violation

	for _, policy := range e.mutating {
		if policy.GetSpec().HasMutateExisting() {
			violations = append(
				violations, existingObjectWarnings(resource, policy, admissionInfo)...,
			)
		}

		if !policy.GetSpec().HasMutateStandard() {
			continue
		}

		policyContext, unsupported, err := e.admissionPolicyContext(
			resource, policy, admissionInfo, (*kyvernov1.Rule).HasMutateStandard,
		)
		if err != nil {
			return resource, nil, err
		}

		violations = append(violations, unsupported...)

		if policyContext == nil {
			continue
		}

		response := e.engine.Mutate(ctx, policyContext.WithAdmissionOperation(true))
		if !response.IsSuccessful() {
			// The mutating webhook does not send a policy's partial patches
			// when any of its rules fail, even with failurePolicy: Ignore.
			violations = append(violations, mutationErrors(ctx, policy, response)...)

			continue
		}

		resource = response.PatchedResource
	}

	return resource, violations, nil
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
