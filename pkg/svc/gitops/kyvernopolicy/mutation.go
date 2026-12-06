package kyvernopolicy

import (
	"context"
	"fmt"

	kyvernov1 "github.com/kyverno/kyverno/api/kyverno/v1"
	kyvernov2 "github.com/kyverno/kyverno/api/kyverno/v2"
	"github.com/kyverno/kyverno/pkg/autogen"
	engineapi "github.com/kyverno/kyverno/pkg/engine/api"
	"github.com/kyverno/kyverno/pkg/engine/mutate/patch"
	engineutils "github.com/kyverno/kyverno/pkg/engine/utils"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func (e *Engine) mutateAdmission(
	ctx context.Context,
	resource unstructured.Unstructured,
	admissionInfo *kyvernov2.RequestInfo,
) (unstructured.Unstructured, []Violation, error) {
	var violations []Violation

	evaluated := resource

	var admissionPatches [][]byte

	for _, policy := range e.mutating {
		if policy.GetSpec().HasMutateExisting() {
			violations = append(
				violations, existingObjectWarnings(evaluated, policy, admissionInfo)...,
			)
		}

		if !policy.GetSpec().HasMutateStandard() {
			continue
		}

		policyContext, unsupported, err := e.admissionPolicyContext(
			evaluated, policy, admissionInfo, mutationPhase,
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
			violations = append(violations, mutationErrors(ctx, policy, response)...)

			// The webhook uses an ignored policy's partial result to evaluate
			// later policies without including its patches in the response.
			if policy.GetSpec().GetFailurePolicy(ctx) == kyvernov1.Ignore {
				evaluated = response.PatchedResource
			}

			continue
		}

		evaluated = response.PatchedResource
		admissionPatches = append(
			admissionPatches,
			patch.ConvertPatches(response.GetPatches()...)...)
	}

	resource, err := applyAdmissionPatches(resource, admissionPatches)
	if err != nil {
		return resource, nil, err
	}

	return resource, violations, nil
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
