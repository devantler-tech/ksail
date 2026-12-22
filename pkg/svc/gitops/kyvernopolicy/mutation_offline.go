package kyvernopolicy

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"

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

// The requester data a rule can read. Roles, the request's UID and extra user info
// are never known offline; the rest is unknown only without an identity.
var (
	neverKnownRequest = regexp.MustCompile(
		`\brequest\.(roles|clusterRoles|uid|userInfo\.(uid|extra))\b`,
	)
	identityRequest = regexp.MustCompile(
		`\brequest\.userInfo\b|\{\{(?:[^}]*[^.\w}])?serviceAccountName(?:space)?\b`,
	)
)

// UnsupportedMutatingPolicy reports a policies.kyverno.io document that changes
// objects at admission: a mutating policy, or an image policy that replaces tags
// with digests. Its changes are not applied, so results for the documents it
// matches may differ from what the cluster admits.
func UnsupportedMutatingPolicy(doc map[string]any) (Violation, bool) {
	apiVersion, _ := doc["apiVersion"].(string)
	kind, _ := doc["kind"].(string)

	groupVersion, err := schema.ParseGroupVersion(apiVersion)
	if err != nil || groupVersion.Group != "policies.kyverno.io" {
		return Violation{}, false
	}

	switch strings.TrimPrefix(kind, "Namespaced") {
	case "MutatingPolicy":
	case "ImageValidatingPolicy":
		pins, set, _ := unstructured.NestedBool(
			doc, "spec", "validationConfigurations", "mutateDigest",
		)
		if set && !pins {
			return Violation{}, false
		}
	default:
		return Violation{}, false
	}

	object := unstructured.Unstructured{Object: doc}

	name := object.GetName()
	if strings.HasPrefix(kind, "Namespaced") {
		name = object.GetNamespace() + "/" + name
	}

	return Violation{
		Policy:      name,
		Message:     kind + " mutations are not applied offline",
		Unsupported: true,
	}, true
}

// withImageDigestDefault returns doc with the API server's default for an
// omitted mutateDigest, which is true.
func withImageDigestDefault(doc map[string]any) map[string]any {
	copied := runtime.DeepCopyJSON(doc)

	rules, _, _ := unstructured.NestedFieldNoCopy(copied, "spec", "rules")
	for _, rule := range asList(rules) {
		fields, _ := rule.(map[string]any)

		for _, verification := range asList(fields["verifyImages"]) {
			image, isMap := verification.(map[string]any)
			if _, set := image["mutateDigest"]; isMap && !set {
				image["mutateDigest"] = true
			}
		}
	}

	return copied
}

func asList(value any) []any {
	list, _ := value.([]any)

	return list
}

// AdmitNamespaces applies the policies' mutations to the Namespaces among docs
// and matches namespaceSelectors against the result, as a cluster matches the
// stored Namespace and not the one in Git. It returns docs with those Namespaces
// replaced. warn receives the mutations that
// could not be evaluated, so the caller can name them; it may be nil.
func (e *Engine) AdmitNamespaces(
	ctx context.Context,
	docs []map[string]any,
	identity *Identity,
	warn func(doc map[string]any, violation Violation),
) ([]map[string]any, error) {
	admitted := make([]map[string]any, len(docs))

	var admissionInfo *kyvernov2.RequestInfo

	if identity != nil {
		requestInfo := identity.requestInfo()
		admissionInfo = &requestInfo
	}

	for index, doc := range docs {
		admitted[index] = doc

		if _, ok := NamespaceDocumentName(doc); !ok || len(e.mutating)+len(e.external) == 0 {
			continue
		}

		resource, violations, err := e.mutateAdmission(
			ctx, unstructured.Unstructured{Object: doc}, admissionInfo,
		)
		if err != nil {
			return nil, err
		}

		if warn != nil {
			for _, violation := range violations {
				warn(doc, violation)
			}
		}

		admitted[index] = resource.Object
	}

	e.namespaces = namespaceLister(admitted)

	return admitted, nil
}

// withoutUnknownInput removes the mutate rules that depend on something this
// offline run does not have, and reports each one that may match resource.
// Evaluating such a rule would apply a made-up default or decide its match on
// missing data, without an error. It returns nil when no mutate rule is left.
func (e *Engine) withoutUnknownInput(
	resource unstructured.Unstructured,
	policy kyvernov1.PolicyInterface,
	admissionInfo *kyvernov2.RequestInfo,
) (kyvernov1.PolicyInterface, []Violation) {
	var (
		kept        []kyvernov1.Rule
		unsupported []Violation
	)

	applyOne := policy.GetSpec().GetApplyRules() == kyvernov1.ApplyOne
	metadataMayChange := false

	for _, rule := range autogen.Default.ComputeRules(policy, resource.GetKind()) {
		if !rule.HasMutateStandard() || !e.mayMatch(
			resource, policy, rule, admissionInfo, metadataMayChange,
		) {
			continue
		}

		// An earlier rule can make a later label or annotation selector match.
		metadataMayChange = !applyOne

		reason := e.unknownInput(rule, admissionInfo != nil)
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

// unknownInput explains which input of rule is not available offline, or returns an
// empty string when all of it is.
func (e *Engine) unknownInput(rule kyvernov1.Rule, identityKnown bool) string {
	if reason := e.unloadableContext(rule); reason != "" {
		return reason
	}

	return unknownRequester(rule, identityKnown)
}

// mayMatch reports whether rule could match resource. Known Namespace labels are
// used, and only what is unknown offline is assumed to match.
func (e *Engine) mayMatch(
	resource unstructured.Unstructured,
	policy kyvernov1.PolicyInterface,
	rule kyvernov1.Rule,
	admissionInfo *kyvernov2.RequestInfo,
	metadataMayChange bool,
) bool {
	single := policyWithAutogenDisabled(policy)
	single.GetSpec().Rules = []kyvernov1.Rule{rule}

	namespaceLabels, err := e.namespaceLabels(resource, single)

	return matchesDespite(
		resource, policy, rule, requesterOf(admissionInfo), namespaceLabels,
		unknownMatch{
			namespace: err != nil,
			metadata:  metadataMayChange,
			subjects:  admissionInfo == nil,
			roles:     true,
		},
	)
}

// unknownRequester explains how rule depends on requester data that is not known
// offline, or returns an empty string when it does not.
func unknownRequester(rule kyvernov1.Rule, identityKnown bool) string {
	unknown := unknownMatch{subjects: !identityKnown, roles: true}
	infos := []kyvernov1.UserInfo{rule.MatchResources.UserInfo}

	filters := append(kyvernov1.ResourceFilters(nil), rule.MatchResources.Any...)
	filters = append(filters, rule.MatchResources.All...)

	if exclude := rule.ExcludeResources; exclude != nil {
		infos = append(infos, exclude.UserInfo)
		filters = append(filters, exclude.Any...)
		filters = append(filters, exclude.All...)
	}

	for _, filter := range filters {
		infos = append(infos, filter.UserInfo)
	}

	if slices.ContainsFunc(infos, unknown.requester) {
		return "it matches or excludes by requester or role, which is unknown offline, " +
			"so its mutation is not applied"
	}

	encoded, err := json.Marshal(rule)
	if err != nil || neverKnownRequest.Match(encoded) ||
		(!identityKnown && identityRequest.Match(encoded)) {
		return "it reads requester data that is unknown offline, so its mutation is not applied"
	}

	return ""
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
	condition, err := e.matchConditions(ctx, resource, policy, admissionInfo)
	if err != nil {
		return nil, nil, err
	}

	if condition.unknown != "" {
		return nil, e.ruleWarnings(
			resource, policy, admissionInfo,
			"this policy's matchConditions cannot be evaluated offline, "+
				"so its mutation is not applied: "+condition.unknown,
			(*kyvernov1.Rule).HasMutateStandard,
		), nil
	}

	if !condition.matches {
		return nil, nil, nil
	}

	offline, unsupported := e.withoutUnknownInput(resource, policy, admissionInfo)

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
func (e *Engine) ruleWarnings(
	resource unstructured.Unstructured,
	policy kyvernov1.PolicyInterface,
	admissionInfo *kyvernov2.RequestInfo,
	message string,
	selected func(*kyvernov1.Rule) bool,
) []Violation {
	var warnings []Violation

	for _, rule := range autogen.Default.ComputeRules(policy, resource.GetKind()) {
		if selected(&rule) && e.mayMatch(resource, policy, rule, admissionInfo, false) {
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
	var warnings []Violation

	for _, policy := range e.external {
		condition, err := e.matchConditions(ctx, resource, policy, admissionInfo)
		if err != nil {
			return nil, err
		}

		if !condition.matches && condition.unknown == "" {
			continue
		}

		warnings = append(warnings, e.ruleWarnings(
			resource, policy, admissionInfo,
			"background mutation requires access to existing cluster resources",
			(*kyvernov1.Rule).HasMutateExisting,
		)...)
		warnings = append(warnings, e.ruleWarnings(
			resource, policy, admissionInfo,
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
