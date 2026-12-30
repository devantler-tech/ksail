package kyvernopolicy

import (
	"slices"

	kyvernov1 "github.com/kyverno/kyverno/api/kyverno/v1"
	kyvernov2 "github.com/kyverno/kyverno/api/kyverno/v2"
	"github.com/kyverno/kyverno/pkg/autogen"
	"github.com/kyverno/kyverno/pkg/engine/policycontext"
)

// warnUnknownRequesterExclusions annotates denials only after Kyverno has
// evaluated the policy. It leaves rule order, errors and mutation results alone.
func warnUnknownRequesterExclusions(
	ctx *policycontext.PolicyContext,
	results []Violation,
) {
	for i := range results {
		result := &results[i]
		if !result.Blocking || result.Error {
			continue
		}

		if requesterCouldExclude(ctx, result.Rule) {
			result.Blocking = false
			result.Unsupported = true
			result.Message = "admission requester is unknown, so a subject exclusion may apply. " +
				result.Message
		}
	}
}

// requesterCouldExclude applies Kyverno's matching rules to a diagnostic copy.
// The known resource constraints and the distinction between any and all remain
// in effect when testing whether an unknown requester could change the result.
func requesterCouldExclude(ctx *policycontext.PolicyContext, name string) bool {
	policy := ctx.Policy()
	resource := ctx.NewResource()
	rules := autogen.Default.ComputeRules(policy, resource.GetKind())

	index := slices.IndexFunc(rules, func(rule kyvernov1.Rule) bool { return rule.Name == name })
	if index < 0 || rules[index].ExcludeResources == nil {
		return false
	}

	rule := rules[index]

	possible := rule.DeepCopy()
	if !broadenSubjectExclusion(possible.ExcludeResources) {
		return false
	}

	labels := ctx.NamespaceLabels()
	request := kyvernov2.RequestInfo{}

	return matchesDespite(resource, policy, rule, request, labels, unknownMatch{}) &&
		!matchesDespite(resource, policy, *possible, request, labels, unknownMatch{})
}

func broadenSubjectExclusion(exclude *kyvernov1.MatchResources) bool {
	filters := exclude.Any
	if len(filters) == 0 {
		filters = exclude.All

		// One requester must fit every filter here, and two filters can name different requesters.
		if countSubjectFilters(filters) > 1 {
			return false
		}
	}

	if len(filters) == 0 {
		return broadenSubjectFilter(&exclude.UserInfo, &exclude.ResourceDescription)
	}

	changed := false

	for i := range filters {
		filter := &filters[i]
		if broadenSubjectFilter(&filter.UserInfo, &filter.ResourceDescription) {
			changed = true
		}
	}

	return changed
}

func countSubjectFilters(filters kyvernov1.ResourceFilters) int {
	count := 0

	for i := range filters {
		if len(filters[i].Subjects) > 0 {
			count++
		}
	}

	return count
}

// Role-based exclusions also require cluster RBAC, which is outside this check.
func broadenSubjectFilter(info *kyvernov1.UserInfo, resource *kyvernov1.ResourceDescription) bool {
	if len(info.Subjects) == 0 || len(info.Roles)+len(info.ClusterRoles) > 0 {
		return false
	}

	unknownMatch{subjects: true}.broaden(info, resource)

	return true
}
