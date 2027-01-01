package kyvernopolicy

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"

	kyvernov1 "github.com/kyverno/kyverno/api/kyverno/v1"
	kyvernov2 "github.com/kyverno/kyverno/api/kyverno/v2"
	"github.com/kyverno/kyverno/pkg/admissionpolicy"
	"github.com/kyverno/kyverno/pkg/autogen"
	"github.com/kyverno/kyverno/pkg/engine/policycontext"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apiserver/pkg/admission"
	"k8s.io/apiserver/pkg/admission/plugin/cel"
	"k8s.io/apiserver/pkg/admission/plugin/webhook/matchconditions"
	"sigs.k8s.io/yaml"
)

// The request data an expression can read. The offline request holds only the object,
// its Namespace, the operation and an identity's user name and groups. Its other
// fields are never known, and an expression that takes the whole request may read
// them; the user name and groups are unknown only without an identity.
// expressionText first removes the quoting and spacing that make no difference.
var (
	neverKnownRequest = regexp.MustCompile(
		`\brequest\.(roles|clusterRoles|uid|userInfo\.(uid|extra)|name|kind|resource|subResource` +
			`|requestKind|requestResource|requestSubResource|dryRun|options)\b` +
			`|(^|[^\w.])request(\s*[})\]|,&=!<>]|\.[*{\[])`,
	)
	identityRequest = regexp.MustCompile(
		`\buserInfo\b|\{\{([^}]*[^.\w}])?serviceAccountName(space)?\b`,
	)
	// readsObject finds variables and the anchors of a strategic merge patch.
	readsObject = regexp.MustCompile(`\{\{|\$\(|"[-+<=^X]?\([^"]*\)":`)
	// arrayPosition finds a JSON patch path that counts the items of a list.
	arrayPosition = regexp.MustCompile(`/\d+(/|$)`)
	// An offline identity holds a user name and groups, so any other use of the user
	// info reads data that is unknown even with one.
	knownUserInfo = regexp.MustCompile(`\brequest\.userInfo\.(username|groups)\b`)
	anyUserInfo   = regexp.MustCompile(`\brequest\.(userInfo\b|\[[^\]]*userInfo\b)`)
	// namespaceRequest finds reads of the Namespace the object is applied to. The cluster
	// fills it in, so an object that does not declare one leaves it unknown.
	// Taking the object or its metadata as a whole can pass the Namespace on.
	namespaceRequest = regexp.MustCompile(
		`\brequest\.(object\.metadata\.)?namespace\b` +
			`|\brequest\.object(\.metadata)?(\s*([^.\w\s]|$)|\.[*{\[])`,
	)
	// namespaceAnchor finds an anchor of a strategic merge patch on a Namespace.
	namespaceAnchor = regexp.MustCompile(`"[-+<=^X]?\(namespace\)":`)
	pathSeparator   = regexp.MustCompile(`(\s|\\[nrt])*\.(\s|\\[nrt])*`)
	// variable finds an innermost variable, as Kyverno does.
	variable = regexp.MustCompile(`\{\{(?:\{[^{}]*\}|[^{}])*\}\}`)
	// quoted finds the quoted field names and literals of an expression without escapes.
	quoted = regexp.MustCompile("\"[^\"]*\"|'[^']*'|`[^`]*`")
	// escapedCharacter finds a character that a quoted identifier writes as \uXXXX. The
	// text is JSON, which doubles the backslash.
	escapedCharacter = regexp.MustCompile(`\\\\u([0-9a-fA-F]{4})`)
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

// NamespaceContext keeps complete documents for admission expressions and partial
// labels for classic validation selectors. A partial set is never a Namespace object.
type NamespaceContext struct {
	Documents     []map[string]any
	PartialLabels map[string]labels.Set
}

// AdmitNamespaces applies the source's admission mutations and returns Namespaces
// with fully known labels. It accepts complete Namespace documents from other sources.
// warn receives the mutations that could not be evaluated; it may be nil.
func (e *Engine) AdmitNamespaces(
	ctx context.Context,
	own, imported []map[string]any,
	identity *Identity,
	warn func(doc map[string]any, violation Violation),
) ([]map[string]any, error) {
	namespaces, err := e.AdmitNamespaceContext(
		ctx,
		own,
		NamespaceContext{Documents: imported},
		identity,
		warn,
	)

	return namespaces.Documents, err
}

// AdmitNamespaceContext applies mutations to the Namespaces rendered by this source.
// Imported context was already admitted by the source that rendered it, with that
// source's policies and requester. A local declaration takes precedence over imported
// partial labels, including when its own labels are unknown.
func (e *Engine) AdmitNamespaceContext(
	ctx context.Context,
	own []map[string]any,
	imported NamespaceContext,
	identity *Identity,
	warn func(doc map[string]any, violation Violation),
) (NamespaceContext, error) {
	var admitted []map[string]any

	unknown := map[string]bool{}
	partial := map[string]labels.Set{}

	for _, doc := range own {
		name, ok := NamespaceDocumentName(doc)
		if !ok {
			continue
		}

		state := &mutationState{}

		if identity != nil {
			requestInfo := identity.requestInfo()
			state.admissionInfo = &requestInfo
		}

		resource, violations, err := e.mutateAdmission(
			ctx, unstructured.Unstructured{Object: doc}, state,
		)
		if err != nil {
			return NamespaceContext{}, err
		}

		if warn != nil {
			for _, violation := range violations {
				warn(doc, violation)
			}
		}

		e.recordNamespaceLabelKnowledge(name, doc, resource.Object, state, unknown, partial)
		admitted = append(admitted, resource.Object)
	}

	for name, known := range imported.PartialLabels {
		if _, rendered := partial[name]; !rendered {
			partial[name] = maps.Clone(known)
		}
	}

	admitted = slices.Concat(knownNamespaces(admitted, unknown), imported.Documents)
	e.namespaces = namespaceLister(admitted)
	e.partialNamespaceLabels = partial

	return NamespaceContext{Documents: admitted, PartialLabels: partial}, nil
}

func (e *Engine) recordNamespaceLabelKnowledge(
	name string,
	rendered, admitted map[string]any,
	state *mutationState,
	unknown map[string]bool,
	partial map[string]labels.Set,
) {
	opaque := state.labelsUnknown || e.unappliedLabelWrite(name)
	unknown[name] = unknown[name] || opaque || len(state.unknownLabelKeys) > 0

	// A repeated Namespace is eligible only for the existing full-label
	// comparison. Partial matching requires a single rendered declaration.
	_, repeated := partial[name]
	partial[name] = nil

	if !repeated && !opaque && len(state.unknownLabelKeys) > 0 {
		partial[name] = unchangedNamespaceLabels(name, rendered, admitted, state.unknownLabelKeys)
	}
}

// knownNamespaces returns one document for each Namespace in admitted whose labels are
// known: it is not in unknown, and all of its documents have the same labels.
func knownNamespaces(admitted []map[string]any, unknown map[string]bool) []map[string]any {
	first := map[string]map[string]any{}

	var order []string

	for _, doc := range admitted {
		name, _ := NamespaceDocumentName(doc)

		earlier, found := first[name]
		if !found {
			first[name] = doc
			order = append(order, name)

			continue
		}

		if !maps.Equal(namespaceDocumentLabels(earlier), namespaceDocumentLabels(doc)) {
			unknown[name] = true
		}
	}

	var known []map[string]any

	for _, name := range order {
		if !unknown[name] {
			known = append(known, first[name])
		}
	}

	return known
}

func namespaceDocumentLabels(doc map[string]any) map[string]string {
	object := unstructured.Unstructured{Object: doc}

	return object.GetLabels()
}

// withoutUnknownInput removes the mutate rules that depend on something this
// offline run does not have, and reports each one that may match resource.
// Evaluating such a rule would apply a made-up default or decide its match on
// missing data, without an error. After one such rule, the rules that depend on
// the object are unknown as well. It returns nil when no mutate rule is left.
func (e *Engine) withoutUnknownInput(
	resource unstructured.Unstructured,
	policy kyvernov1.PolicyInterface,
	state *mutationState,
) (kyvernov1.PolicyInterface, []Violation) {
	var (
		kept        []kyvernov1.Rule
		unsupported []Violation
	)

	applyOne := policy.GetSpec().GetApplyRules() == kyvernov1.ApplyOne
	uncertain := state.uncertain
	metadataMayChange := state.uncertain

	for _, rule := range autogen.Default.ComputeRules(policy, resource.GetKind()) {
		if !rule.HasMutateStandard() || !e.mayMatch(
			resource, policy, rule, state.admissionInfo, metadataMayChange,
		) {
			continue
		}

		// An earlier rule can make a later label or annotation selector match.
		metadataMayChange = metadataMayChange || !applyOne

		reason := cmp.Or(
			e.unknownInput(rule, state.admissionInfo != nil, requestNamespaceKnown(resource)),
			unknownNamespaceFilter(resource, policy, rule),
			unknownAfterEarlierRule(rule, applyOne && len(unsupported) > 0, uncertain),
		)

		if reason == "" {
			kept = append(kept, rule)
			// The caller reports a rule whose Namespace labels are unknown.
			uncertain = uncertain || e.namespaceUnknown(resource, policy, rule)

			continue
		}

		uncertain = true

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

// unknownAfterEarlierRule explains why a rule's result is unknown because of a mutation
// before it, or returns an empty string when it is known.
func unknownAfterEarlierRule(rule kyvernov1.Rule, mayNotRun, objectUnknown bool) string {
	switch {
	case mayNotRun:
		return "an earlier rule cannot be evaluated offline and this policy sets " +
			"applyRules: One, so whether this rule runs is unknown"
	case objectUnknown && dependsOnObject(rule):
		return "it depends on the object, which an earlier mutation that cannot be " +
			"evaluated offline may change, so its mutation is not applied"
	default:
		return ""
	}
}

// unknownNamespaceFilter explains that a Namespace the object does not declare decides
// whether rule applies, or returns an empty string when it does not.
func unknownNamespaceFilter(
	resource unstructured.Unstructured, policy kyvernov1.PolicyInterface, rule kyvernov1.Rule,
) string {
	unknown := unknownMatch{undeclared: undeclaredNamespace(resource)}

	if (unknown.undeclared && policy.IsNamespaced()) || !unknown.decides(rule) {
		return "whether it applies depends on the object's namespace, which the object does " +
			"not declare and is unknown offline, so its mutation is not applied"
	}

	return ""
}

func (e *Engine) namespaceUnknown(
	resource unstructured.Unstructured, policy kyvernov1.PolicyInterface, rule kyvernov1.Rule,
) bool {
	single := policyWithAutogenDisabled(policy)
	single.GetSpec().Rules = []kyvernov1.Rule{rule}

	_, err := e.namespaceLabels(resource, single, mutationPhase)

	return err != nil
}

// dependsOnObject reports whether the object's content can decide if rule applies or
// what it writes. A rule that matches by kind, name or Namespace and writes fixed
// values does not depend on it.
func dependsOnObject(rule kyvernov1.Rule) bool {
	if !(unknownMatch{metadata: true}).decides(rule) {
		return true
	}

	if len(rule.Context)+len(rule.CELPreconditions)+len(rule.Mutation.ForEachMutation) > 0 ||
		rule.GetAnyAllConditions() != nil {
		return true
	}

	encoded, err := ruleText(rule.Mutation)

	return err != nil || readsObject.MatchString(encoded) ||
		patchReadsObject(rule.Mutation.PatchesJSON6902)
}

// patchReadsObject reports whether a JSON patch needs a value that is already in the
// object, or counts the items of a list that another mutation may have changed.
func patchReadsObject(patch string) bool {
	var operations []struct {
		Op   string `json:"op"`
		Path string `json:"path"`
	}

	err := yaml.Unmarshal([]byte(patch), &operations)
	if err != nil {
		return true
	}

	for _, operation := range operations {
		if operation.Op != "add" || arrayPosition.MatchString(operation.Path) {
			return true
		}
	}

	return false
}

// ruleText returns value as JSON in which <, > and & stand for themselves. The encoder
// escapes them, which would hide an anchor or an operator from the patterns above.
func ruleText(value any) (string, error) {
	encoded, err := json.Marshal(value)
	if err != nil {
		return "", fmt.Errorf("encode rule: %w", err)
	}

	return strings.NewReplacer(`\u003c`, "<", `\u003e`, ">", `\u0026`, "&").
		Replace(string(encoded)), nil
}

// ruleExpressions returns the text of rule without the fixed text of its patches, which
// is written to the object as it stands and reads nothing, whatever it says.
func ruleExpressions(rule kyvernov1.Rule) (string, error) {
	encoded, err := json.Marshal(rule)
	if err != nil {
		return "", fmt.Errorf("encode rule: %w", err)
	}

	var decoded any

	err = json.Unmarshal(encoded, &decoded)
	if err != nil {
		return "", fmt.Errorf("decode rule: %w", err)
	}

	return ruleText(withoutFixedPatchText(decoded))
}

// withoutFixedPatchText returns value, a part of a rule, with each patch in it replaced
// by its texts that hold a variable.
func withoutFixedPatchText(value any) any {
	switch typed := value.(type) {
	case map[string]any:
		for key, child := range typed {
			if key == "patchStrategicMerge" || key == "patchesJson6902" {
				typed[key] = variableTexts(child)
			} else {
				typed[key] = withoutFixedPatchText(child)
			}
		}
	case []any:
		for index, child := range typed {
			typed[index] = withoutFixedPatchText(child)
		}
	case string:
		return withoutLiterals(typed)
	}

	return value
}

// variableTexts returns the field names and values in patch that hold a variable.
func variableTexts(patch any) []string {
	var texts []string

	switch typed := patch.(type) {
	case map[string]any:
		for key, child := range typed {
			texts = append(texts, variableTexts(key)...)
			texts = append(texts, variableTexts(child)...)
		}
	case []any:
		for _, child := range typed {
			texts = append(texts, variableTexts(child)...)
		}
	case string:
		if strings.Contains(typed, "{{") {
			texts = append(texts, withoutLiterals(typed))
		}
	}

	return texts
}

// withoutLiterals empties the quoted literals in the variables of text. They stand for
// themselves, so {{ 'request.name' }} reads no request. A variable with an escape is kept
// as it is, because the escape can move the end of a literal.
func withoutLiterals(text string) string {
	return variable.ReplaceAllStringFunc(text, func(expression string) string {
		if strings.Contains(expression, `\`) {
			return expression
		}

		return quoted.ReplaceAllStringFunc(expression, func(token string) string {
			// Double quotes hold a field name, which is read.
			if token[0] == '"' {
				return token
			}

			return token[:1] + token[:1]
		})
	})
}

// unknownInput explains which input of rule is not available offline, or returns an
// empty string when all of it is.
func (e *Engine) unknownInput(rule kyvernov1.Rule, identityKnown, namespaceKnown bool) string {
	if reason := e.unloadableContext(rule); reason != "" {
		return reason
	}

	return unknownRequester(rule, identityKnown, namespaceKnown)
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

	namespaceLabels, err := e.namespaceLabels(resource, single, mutationPhase)

	return matchesDespite(
		resource, policy, rule, requesterOf(admissionInfo), namespaceLabels,
		unknownMatch{
			namespace:  err != nil,
			undeclared: undeclaredNamespace(resource),
			metadata:   metadataMayChange,
			subjects:   admissionInfo == nil,
			roles:      true,
		},
	)
}

// unknownRequester explains how rule depends on request data that is not known
// offline, or returns an empty string when it does not.
func unknownRequester(rule kyvernov1.Rule, identityKnown, namespaceKnown bool) string {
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

	encoded, err := ruleExpressions(rule)
	expressions := expressionText(encoded)

	if err != nil || readsUnknownRequest(expressions, identityKnown, namespaceKnown) ||
		(!namespaceKnown && anchorsNamespace(rule.Mutation)) {
		return "it reads request data that is unknown offline, so its mutation is not applied"
	}

	return ""
}

// anchorsNamespace reports whether a patch of mutation depends on a Namespace that is
// already in the object.
func anchorsNamespace(mutation any) bool {
	encoded, err := ruleText(mutation)

	return err != nil || namespaceAnchor.MatchString(encoded)
}

// readsUnknownRequest reports whether expressions read a request field that the offline
// request does not hold.
func readsUnknownRequest(expressions string, identityKnown, namespaceKnown bool) bool {
	return neverKnownRequest.MatchString(expressions) ||
		anyUserInfo.MatchString(knownUserInfo.ReplaceAllString(expressions, "")) ||
		(!identityKnown && identityRequest.MatchString(expressions)) ||
		(!namespaceKnown && namespaceRequest.MatchString(expressions))
}

// expressionText returns text, which may be JSON, with the field paths of its
// expressions in one form: request . "user\u0049nfo" becomes request.userInfo.
func expressionText(text string) string {
	decoded := escapedCharacter.ReplaceAllStringFunc(text, func(escaped string) string {
		code, err := strconv.ParseUint(escaped[len(escaped)-4:], 16, 16)
		if err != nil {
			return escaped
		}

		return string(rune(code))
	})

	return pathSeparator.ReplaceAllString(strings.ReplaceAll(decoded, `\"`, ""), ".")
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
	state *mutationState,
	requestContext *policycontext.PolicyContext,
) (*policycontext.PolicyContext, []Violation, error) {
	offline, unsupported, err := e.offlineMutations(ctx, resource, policy, state)
	if err != nil || offline == nil {
		return nil, unsupported, err
	}

	policyContext, unknown, err := e.admissionPolicyContext(
		resource, offline, state.admissionInfo, mutationPhase, requestContext,
	)

	return policyContext, append(unsupported, unknown...), err
}

// offlineMutations returns the part of policy whose mutations can be evaluated
// offline, or nil when there is none, and reports the rest by name.
func (e *Engine) offlineMutations(
	ctx context.Context,
	resource unstructured.Unstructured,
	policy kyvernov1.PolicyInterface,
	state *mutationState,
) (kyvernov1.PolicyInterface, []Violation, error) {
	condition, err := e.matchConditions(ctx, resource, policy, state)
	if err != nil {
		return nil, nil, err
	}

	if condition.unknown != "" {
		return nil, e.ruleWarnings(
			resource, policy, state,
			"this policy's matchConditions cannot be evaluated offline, "+
				"so its mutation is not applied: "+condition.unknown,
			(*kyvernov1.Rule).HasMutateStandard,
		), nil
	}

	if !condition.matches {
		return nil, nil, nil
	}

	offline, unsupported := e.withoutUnknownInput(resource, policy, state)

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

// matchConditions evaluates the policy's webhook match conditions. The cluster does so
// twice: the API server before it calls the policy's webhook, and Kyverno before it
// applies the policy. A create request has no old object, which the API server passes on
// as null and Kyverno as an object without fields, so the conditions must hold for both.
// An evaluation error is kept in the result for the caller to report.
func (e *Engine) matchConditions(
	ctx context.Context,
	resource unstructured.Unstructured,
	policy kyvernov1.PolicyInterface,
	state *mutationState,
) (conditionResult, error) {
	conditions := policy.GetSpec().GetMatchConditions()
	if len(conditions) == 0 {
		return conditionResult{matches: true}, nil
	}

	unknown, err := unknownCondition(conditions, state, requestNamespaceKnown(resource))
	if err != nil || unknown != "" {
		return conditionResult{unknown: unknown}, err
	}

	policyContext, err := policycontext.NewPolicyContext(
		e.jp, resource, kyvernov1.Create, state.admissionInfo, e.config,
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

	compiler, err := admissionpolicy.NewCompiler(conditions, nil)
	if err != nil {
		return conditionResult{}, fmt.Errorf(
			"compile match conditions for %s: %w", policyName(policy), err,
		)
	}

	filter := compiler.CompileMatchConditions(cel.OptionalVariableDeclarations{})
	matcher := matchconditions.NewMatcher(filter, nil, policy.GetKind(), "", policy.GetName())
	user := admissionpolicy.NewUser(policyContext.AdmissionInfo().AdmissionUserInfo)

	for _, oldObject := range []runtime.Object{nil, previous.DeepCopyObject()} {
		versioned, err := versionedAttributes(admission.NewAttributesRecord(
			created.DeepCopyObject(), oldObject, gvk,
			created.GetNamespace(), created.GetName(),
			schema.GroupVersionResource(policyContext.RequestResource()), subresource,
			admission.Operation(policyContext.Operation()), nil, false, &user,
		))
		if err != nil {
			return conditionResult{}, err
		}

		result := matcher.Match(ctx, versioned, nil, nil)
		if unknown := errorText(result.Error); unknown != "" || !result.Matches {
			return conditionResult{unknown: unknown}, nil
		}
	}

	return conditionResult{matches: true}, nil
}

func versionedAttributes(attributes admission.Attributes) (*admission.VersionedAttributes, error) {
	scheme := runtime.NewScheme()
	scheme.AddKnownTypes(attributes.GetKind().GroupVersion())

	versioned, err := admission.NewVersionedAttributes(
		attributes, attributes.GetKind(), admission.NewObjectInterfacesFromScheme(scheme),
	)
	if err != nil {
		return nil, fmt.Errorf("prepare match condition input: %w", err)
	}

	return versioned, nil
}

// ruleWarnings reports each rule of policy that selected accepts and that may
// match resource as not evaluable offline. A reported mutation of the object itself
// can make a later rule's label or annotation selector match.
func (e *Engine) ruleWarnings(
	resource unstructured.Unstructured,
	policy kyvernov1.PolicyInterface,
	state *mutationState,
	message string,
	selected func(*kyvernov1.Rule) bool,
) []Violation {
	var warnings []Violation

	applyOne := policy.GetSpec().GetApplyRules() == kyvernov1.ApplyOne
	metadataMayChange := state.uncertain

	for _, rule := range autogen.Default.ComputeRules(policy, resource.GetKind()) {
		if !selected(&rule) || !e.mayMatch(
			resource, policy, rule, state.admissionInfo, metadataMayChange,
		) {
			continue
		}

		metadataMayChange = metadataMayChange || (!applyOne && rule.HasMutateStandard())

		warnings = append(warnings, Violation{
			Policy: policyName(policy), Rule: rule.Name, Message: message, Unsupported: true,
		})
	}

	return warnings
}

// externalMutationWarnings names the applicable mutations that need a live
// cluster or a registry: changes to other, existing objects, and image tags
// rewritten to digests.
func (e *Engine) externalMutationWarnings(
	ctx context.Context,
	resource unstructured.Unstructured,
	state *mutationState,
) ([]Violation, error) {
	var warnings []Violation

	for _, policy := range e.external {
		condition, err := e.matchConditions(ctx, resource, policy, state)
		if err != nil {
			return nil, err
		}

		if !condition.matches && condition.unknown == "" {
			continue
		}

		existing := e.ruleWarnings(
			resource, policy, state,
			"background mutation requires access to existing cluster resources",
			(*kyvernov1.Rule).HasMutateExisting,
		)
		warnings = append(warnings, existing...)
		// It can change the Namespace that starts it too.
		state.labelsUnknown = state.labelsUnknown || unknownLabelWrite(policy, existing)

		if e.observed {
			continue
		}

		warnings = append(warnings, e.ruleWarnings(
			resource, policy, state,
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
