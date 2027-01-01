package workload

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/devantler-tech/ksail/v7/pkg/fsutil"
	"github.com/devantler-tech/ksail/v7/pkg/svc/gitops/kyvernopolicy"
	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	kyvernov1 "github.com/kyverno/kyverno/api/kyverno/v1"
	kyvernov2 "github.com/kyverno/kyverno/api/kyverno/v2"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/tools/cache"
)

// ErrKyvernoPolicyViolation is returned when a rendered document fails a Kyverno
// rule that a cluster enforcing the policy would reject at admission.
var ErrKyvernoPolicyViolation = errors.New("kyverno policy violation")

// kyvernoPoliciesFlagName is the validate flag that turns the Kyverno policy
// check on or off.
const kyvernoPoliciesFlagName = "kyverno-policies"

// kyvernoPoliciesFlagDescription is the --kyverno-policies help text. It states
// the scope, because a check that silently covers less than it appears to is
// worse than none.
const kyvernoPoliciesFlagDescription = "Evaluate the source's own Kyverno ClusterPolicy and " +
	"Policy admission mutate and validate rules, and its CEL-based ValidatingPolicy and " +
	"NamespacedValidatingPolicy validations, against the rendered manifests as if each " +
	"document were being created. " +
	"Supported admission mutations run before validation on the same object. A mutation " +
	"that cannot be evaluated offline is not applied, nor is a later one that depends on " +
	"the object; each is reported by policy and rule name, as are background mutations " +
	"that target existing objects. " +
	"On by default when ksail.yaml sets spec.cluster.policyEngine to Kyverno, off " +
	"otherwise; --kyverno-policies=false turns it off. Each kustomization is evaluated " +
	"against the policies in its own rendered output plus every cluster-scoped " +
	"ClusterPolicy and ValidatingPolicy any other kustomization renders (its own copy of " +
	"a same-named policy wins); a namespaced Policy or NamespacedValidatingPolicy applies " +
	"only within the kustomization that renders it, loose YAML files are not evaluated, and other " +
	"policies.kyverno.io kinds are not supported. A policies.kyverno.io PolicyException that any " +
	"kustomization renders, in whichever namespace, exempts what its matchConditions select from " +
	"the ValidatingPolicy or NamespacedValidatingPolicy it names, and the exempt resources are " +
	"listed; one that cannot be decided offline exempts nothing, but turns the failure into a " +
	"warning. A kyverno.io/v2 PolicyException with resource-only matching exempts the matched " +
	"resources from the classic rules it names. Exceptions that require other inputs are reported " +
	"and do not exempt any resource. When the tree renders Flux Kustomizations " +
	"reading its own flux-system source, admission follows them: each one's spec.path (resolved " +
	"against the Git top level for a GitRepository, otherwise against the source directory) is " +
	"built the way Flux builds it (its targetNamespace, patches, images and components merged into " +
	"the folder's kustomization, or into one Flux generates for a folder without one; a child " +
	"Kustomization is read from its parent's composed output; its commonMetadata labels and " +
	"annotations are then set on every object it applies), as its serviceAccountName in its own " +
	"namespace or else as the kustomize-controller service account; a folder another folder " +
	"includes is evaluated only through it unless a Flux Kustomization also applies it, in " +
	"which case it is also evaluated with that binding's identity and composed output; a " +
	"failure in a folder no Flux Kustomization applies " +
	"is reported as unbound; and a path outside the validated tree, a missing path, or two " +
	"Flux Kustomizations applying one folder differently, a spec field validation does not " +
	"reproduce (such as kubeConfig), or bindings that never settle, each " +
	"fail by name. Without them, " +
	"every kustomization is evaluated as rendered with no requester identity, in the namespace " +
	"each document declares (a policy that depends on the namespace of a namespaced document " +
	"that declares none is reported as a warning). A ValidatingPolicy that calls the http " +
	"library, or a CEL lookup of cluster, " +
	"registry or global-context data, cannot be evaluated offline. A classic policy's Kubernetes " +
	"apiCall context requires a reviewed --kyverno-api-call-responses fixture; the fixture never " +
	"enables live cluster or service access, and a missing response fails a validation closed " +
	"and leaves a mutation out with a warning. Namespace labels come " +
	"from the kustomization's own Namespaces first, then from " +
	"a Namespace another kustomization renders, unless two render it with different labels. " +
	"For an unrendered Namespace, selectors are evaluated only when Kubernetes' immutable " +
	"kubernetes.io/metadata.name label determines the result; other labels remain unknown. " +
	"Repeated unknown-namespace warnings are grouped by policy, rule, namespace and reason, " +
	"with evaluation, resource and source counts and a representative example. " +
	"A rule a cluster would enforce fails validation; an audit-only failure or a rule that " +
	"cannot be evaluated offline is reported as a warning."

// evaluateKyvernoDocuments applies the Kyverno policies found in data to every
// other document in data. It is a no-op when enabled is false or data holds no
// policies.
//
// Policies and Namespace documents are collected from the whole stream, whatever
// the skip-kinds say, because they are evaluation context: policies are what is
// applied, and Namespaces supply namespace metadata to other documents' rules.
// A Namespace is also an object the cluster admits, so it is evaluated like any
// other document unless its kind is skipped. Only documents whose kind is not
// skipped are evaluated, so a skipped kind cannot surface a policy failure — the
// same exclusion kubeconform and the CEL rules honour.
//
// Blocking violations are aggregated into an ErrKyvernoPolicyViolation. Everything
// else — an audit-only failure, an evaluation error the policy does not block on,
// and a rule that cannot be evaluated offline — is recorded in sink for reporting
// after the progress group. A policy that does not decode is an error: skipping it
// would report a clean run for a policy that was never applied.
//
// shared holds what the rest of the validated tree contributes (see
// kyvernoShared): the cluster-scoped policies other kustomizations render, which
// are applied to data's documents too, and the Namespaces they render, which only
// supply labels. A kustomization's own policy or Namespace of the same name always
// wins, and nothing shared is evaluated as a target here — each document is
// evaluated by the kustomization that renders it.
func evaluateKyvernoDocuments(
	ctx context.Context,
	enabled bool,
	data []byte,
	source string,
	skipKinds []string,
	sink *celViolationSink,
	attribution map[string]string,
	shared kyvernoShared,
	apiCallResponses kyvernopolicy.APICallResponses,
	identity *kyvernopolicy.Identity,
) error {
	if !enabled {
		return nil
	}

	docs := decodeDocuments(data)

	split, err := prepareKyvernoDocuments(docs, skipKinds, source, sink, attribution)
	if err != nil {
		return fmt.Errorf("%s: %w", source, err)
	}

	split.addSharedClusterPolicies(docs, shared.policies)

	if len(split.policies) == 0 && len(split.celPolicies) == 0 {
		return nil
	}

	engine := newKyvernoEngine(split, apiCallResponses)

	namespaces, err := engine.AdmitNamespaceContext(
		ctx,
		docs,
		shared.importedNamespaces(docs),
		identity,
		skippedNamespaceWarner(skipKinds, source, sink, attribution),
	)
	if err != nil {
		return fmt.Errorf("apply Kyverno mutations to Namespaces in %s: %w", source, err)
	}

	celEngine, err := split.celEngine(namespaces.Documents)
	if err != nil {
		return fmt.Errorf("load Kyverno ValidatingPolicies in %s: %w", source, err)
	}

	blocking, err := evaluateKyvernoTargets(
		ctx, engine, celEngine, split.targets, source, sink, attribution, identity,
	)
	if err != nil {
		return err
	}

	if len(blocking) > 0 {
		return kyvernoAdmissionErrors(blocking)
	}

	return nil
}

func prepareKyvernoDocuments(
	docs []map[string]any,
	skipKinds []string,
	source string,
	sink *celViolationSink,
	attribution map[string]string,
) (kyvernoSplit, error) {
	err := warnUnsupportedKyvernoDocuments(docs, source, sink, attribution)
	if err != nil {
		return kyvernoSplit{}, err
	}

	return splitKyvernoPolicies(docs, skipKinds)
}

// warnUnsupportedKyvernoDocuments names policies and exceptions whose effects
// are not applied offline, even if their kustomization has no targets. An invalid
// classic exception is an input error, just as an invalid CEL exception is.
func warnUnsupportedKyvernoDocuments(
	docs []map[string]any,
	source string,
	sink *celViolationSink,
	attribution map[string]string,
) error {
	for _, doc := range docs {
		violation, found := kyvernopolicy.UnsupportedMutatingPolicy(doc)
		if kyvernopolicy.IsClassicPolicyException(doc) {
			exception, err := kyvernopolicy.DecodeClassicPolicyException(doc)
			if err != nil {
				return fmt.Errorf("load classic Kyverno PolicyException: %w", err)
			}

			if reason := kyvernopolicy.ClassicExceptionLimitation(exception); reason != "" {
				violation = kyvernopolicy.Violation{
					Policy: cache.MetaObjectToName(exception).
						String(),
					Message:     reason,
					Unsupported: true,
				}
				found = true
			}
		}

		if found {
			described := describeKyvernoViolation(violation, doc, source, attribution)
			sink.addKyverno(violation, doc, source, described)
		}
	}

	return nil
}

// skippedNamespaceWarner records the mutations that could not be applied to this
// source's own Namespaces when Namespace is a skipped kind. Otherwise evaluating
// the Namespace itself already names them, and nil is returned.
func skippedNamespaceWarner(
	skipKinds []string,
	source string,
	sink *celViolationSink,
	attribution map[string]string,
) func(map[string]any, kyvernopolicy.Violation) {
	if !slices.Contains(skipKinds, "Namespace") {
		return nil
	}

	return func(doc map[string]any, violation kyvernopolicy.Violation) {
		described := describeKyvernoViolation(violation, doc, source, attribution)
		sink.addKyverno(violation, doc, source, described)
	}
}

// newKyvernoEngine returns an engine for split's policies that answers API calls from
// apiCallResponses, when the caller supplied any.
func newKyvernoEngine(
	split kyvernoSplit, apiCallResponses kyvernopolicy.APICallResponses,
) *kyvernopolicy.Engine {
	options := []kyvernopolicy.EngineOption{
		kyvernopolicy.WithUnappliedPolicies(split.unapplied),
		kyvernopolicy.WithClassicPolicyExceptions(split.classicExceptions),
	}
	if apiCallResponses != nil {
		options = append(options, kyvernopolicy.WithAPICallResponses(apiCallResponses))
	}

	return kyvernopolicy.NewEngine(split.policies, nil, options...)
}

// evaluateKyvernoTargets evaluates every target document and returns the
// described blocking violations. Non-blocking violations are recorded in sink.
func evaluateKyvernoTargets(
	ctx context.Context,
	engine *kyvernopolicy.Engine,
	celEngine *kyvernopolicy.CELEngine,
	targets []map[string]any,
	source string,
	sink *celViolationSink,
	attribution map[string]string,
	identity *kyvernopolicy.Identity,
) ([]string, error) {
	var blocking []string

	for _, doc := range targets {
		violations, err := evaluateKyvernoDocument(ctx, engine, celEngine, doc, source, identity)
		if err != nil {
			return nil, err
		}

		for _, violation := range violations {
			if violation.ExemptedBy != "" {
				sink.addExemption(violation, doc)

				continue
			}

			described := describeKyvernoViolation(violation, doc, source, attribution)

			if violation.Blocking {
				blocking = append(blocking, described)

				continue
			}

			sink.addKyverno(violation, doc, source, described)
		}
	}

	return blocking, nil
}

// evaluateKyvernoDocument applies both the kyverno.io policies and the CEL
// ValidatingPolicies to one document and returns their combined violations.
func evaluateKyvernoDocument(
	ctx context.Context,
	engine *kyvernopolicy.Engine,
	celEngine *kyvernopolicy.CELEngine,
	doc map[string]any,
	source string,
	identity *kyvernopolicy.Identity,
) ([]kyvernopolicy.Violation, error) {
	admitted, violations, err := engine.EvaluateAdmission(ctx, doc, identity)
	if err != nil {
		return nil, fmt.Errorf("evaluate Kyverno policies in %s: %w", source, err)
	}

	celViolations, err := celEngine.EvaluateAs(ctx, admitted, identity)
	if err != nil {
		return nil, fmt.Errorf("evaluate Kyverno ValidatingPolicies in %s: %w", source, err)
	}

	violations = append(violations, celViolations...)

	return violations, nil
}

// decodeDocuments decodes every mapping document in data, dropping empty and
// non-mapping documents. Splitting trims a document's final newline, which a literal
// block that ends the document keeps as part of its value, so it is put back.
func decodeDocuments(data []byte) []map[string]any {
	var docs []map[string]any

	for _, docBytes := range fsutil.SplitYAMLDocuments(data) {
		obj, ok := decodeDocumentObject(slices.Concat(docBytes, []byte("\n")))
		if ok {
			docs = append(docs, obj)
		}
	}

	return docs
}

// kyvernoAdmissionErrors retains individual findings for deduplication.
type kyvernoAdmissionErrors []string

func (v kyvernoAdmissionErrors) Error() string {
	return fmt.Sprintf("%s:\n  %s", ErrKyvernoPolicyViolation, strings.Join(v, "\n  "))
}

func (v kyvernoAdmissionErrors) Unwrap() error {
	return ErrKyvernoPolicyViolation
}

// admittedOutput is what the cluster is asked to admit from one folder, and the
// requester that applies it, which is nil when it is unknown.
type admittedOutput struct {
	directory string
	data      []byte
	identity  *kyvernopolicy.Identity
}

// admitNamespaces returns the Namespaces of output as the cluster stores them, after
// the mutations of output's own policies and the shared ones.
func (output admittedOutput) admitNamespaces(
	ctx context.Context,
	docs []map[string]any,
	policies []kyvernoPolicyDocument,
	apiCallResponses kyvernopolicy.APICallResponses,
) (kyvernopolicy.NamespaceContext, error) {
	split, err := splitKyvernoPolicies(docs, nil)
	if err != nil {
		return kyvernopolicy.NamespaceContext{}, err
	}

	split.addSharedClusterPolicies(docs, policies)

	admitted, err := newKyvernoEngine(split, apiCallResponses).
		AdmitNamespaceContext(ctx, docs, kyvernopolicy.NamespaceContext{}, output.identity, nil)
	if err != nil {
		return kyvernopolicy.NamespaceContext{}, fmt.Errorf("admit Namespaces: %w", err)
	}

	return admitted, nil
}

// sharedNamespaces collects the Namespaces rendered across every kustomization's
// output, so a namespaced document in one kustomization can be evaluated against a
// namespaceSelector whose Namespace another renders. Each output admits its own, and
// every other one uses that result: its policies and requester decide the labels.
//
// Full context requires consistent rendered and admitted labels. A partial set can
// come from just one declaration, so conflicting or repeated declarations cannot
// let a selector rely on a label from only one of them.
func sharedNamespaces(
	ctx context.Context,
	outputs []admittedOutput,
	policies []kyvernoPolicyDocument,
	apiCallResponses kyvernopolicy.APICallResponses,
) kyvernopolicy.NamespaceContext {
	rendered, admitted := namespaceVariants{}, namespaceVariants{}
	partial := map[string]labels.Set{}

	for _, output := range outputs {
		docs := decodeDocuments(output.data)
		if !slices.ContainsFunc(docs, isNamespaceDocument) {
			continue
		}

		own, err := output.admitNamespaces(ctx, docs, policies, apiCallResponses)
		if err != nil {
			// The output's own evaluation reports the error.
			own = kyvernopolicy.NamespaceContext{}
		}

		recordNamespaceVariants(docs, own, rendered, admitted, partial)
	}

	var shared []map[string]any

	for _, name := range slices.Sorted(maps.Keys(admitted)) {
		if rendered[name] != nil && admitted[name] != nil {
			shared = append(shared, admitted[name])
		}
	}

	return kyvernopolicy.NamespaceContext{Documents: shared, PartialLabels: partial}
}

// recordNamespaceVariants joins one output's declarations to its admission results.
func recordNamespaceVariants(
	docs []map[string]any,
	own kyvernopolicy.NamespaceContext,
	rendered, admitted namespaceVariants,
	partial map[string]labels.Set,
) {
	for _, doc := range docs {
		name, ok := kyvernopolicy.NamespaceDocumentName(doc)
		if !ok {
			continue
		}

		_, repeated := rendered[name]
		rendered.add(name, doc)

		if repeated {
			delete(partial, name)
		} else if known := own.PartialLabels[name]; rendered[name] != nil && len(known) > 0 {
			partial[name] = known
		}

		index := slices.IndexFunc(own.Documents, func(candidate map[string]any) bool {
			candidateName, _ := kyvernopolicy.NamespaceDocumentName(candidate)

			return candidateName == name
		})
		if index < 0 {
			admitted[name] = nil
		} else {
			admitted.add(name, own.Documents[index])
		}
	}
}

func isNamespaceDocument(doc map[string]any) bool {
	_, ok := kyvernopolicy.NamespaceDocumentName(doc)

	return ok
}

// namespaceVariants holds one document for each Namespace, or nil for a Namespace whose
// labels are unknown.
type namespaceVariants map[string]map[string]any

// add records doc as a variant of the named Namespace. Labels that cannot be read are
// unknown, exactly like conflicting ones.
func (v namespaceVariants) add(name string, doc map[string]any) {
	labels, _, err := unstructured.NestedStringMap(doc, "metadata", "labels")

	earlier, found := v[name]
	if !found {
		earlier = doc
	}

	earlierLabels, _, _ := unstructured.NestedStringMap(earlier, "metadata", "labels")

	if err != nil || earlier == nil || !maps.Equal(earlierLabels, labels) {
		v[name] = nil

		return
	}

	v[name] = earlier
}

// importedNamespaces filters complete Namespace documents to those that docs doesn't
// render. The admission engine handles local precedence for partial labels.
func (shared kyvernoShared) importedNamespaces(
	docs []map[string]any,
) kyvernopolicy.NamespaceContext {
	own := map[string]struct{}{}

	for _, doc := range docs {
		if name, ok := kyvernopolicy.NamespaceDocumentName(doc); ok {
			own[name] = struct{}{}
		}
	}

	imported := kyvernopolicy.NamespaceContext{PartialLabels: shared.namespaces.PartialLabels}

	for _, doc := range shared.namespaces.Documents {
		name, _ := kyvernopolicy.NamespaceDocumentName(doc)
		if _, rendered := own[name]; !rendered {
			imported.Documents = append(imported.Documents, doc)
		}
	}

	return imported
}

// kyvernoShared is what the whole validated tree contributes to each
// kustomization's Kyverno evaluation: the Namespaces rendered anywhere (see
// sharedNamespaces) and the cluster-scoped policies rendered anywhere (see
// sharedClusterPolicies).
type kyvernoShared struct {
	namespaces kyvernopolicy.NamespaceContext
	policies   []kyvernoPolicyDocument
}

// kyvernoPolicyDocument holds one decoded Kyverno policy or exception. For
// policies and exceptions shared across outputs, key identifies duplicates.
type kyvernoPolicyDocument struct {
	key              string
	classic          kyvernov1.PolicyInterface
	cel              policiesv1beta1.ValidatingPolicyLike
	exception        *policiesv1beta1.PolicyException
	classicException *kyvernov2.PolicyException
	// unapplied is a mutating policy that is not applied offline.
	unapplied map[string]any
}

func decodeKyvernoPolicyDocument(doc map[string]any) (kyvernoPolicyDocument, error) {
	var (
		policy kyvernoPolicyDocument
		err    error
		kind   string
	)

	switch {
	case kyvernopolicy.IsPolicy(doc):
		policy.classic, err = kyvernopolicy.DecodePolicy(doc)
		kind = "Kyverno policy"
	case kyvernopolicy.IsValidatingPolicy(doc):
		policy.cel, err = kyvernopolicy.DecodeValidatingPolicy(doc)
		kind = "Kyverno ValidatingPolicy"
	case kyvernopolicy.IsClusterMutatingPolicy(doc):
		policy.unapplied = doc
	case kyvernopolicy.IsPolicyException(doc):
		policy.exception, err = kyvernopolicy.DecodePolicyException(doc)
		kind = "Kyverno PolicyException"
	case kyvernopolicy.IsClassicPolicyException(doc):
		policy.classicException, err = kyvernopolicy.DecodeClassicPolicyException(doc)
		kind = "classic Kyverno PolicyException"
	}

	if err != nil {
		return kyvernoPolicyDocument{}, fmt.Errorf("load %s: %w", kind, err)
	}

	return policy, nil
}

// clusterPolicyKey identifies a cluster-scoped policy document by kind and name,
// and an exception by its namespace too, the identity a cluster stores it under. ok
// is false for any other document.
func clusterPolicyKey(doc map[string]any) (string, bool) {
	object := unstructured.Unstructured{Object: doc}
	if kyvernopolicy.IsClassicPolicyException(doc) {
		return "kyverno.io/PolicyException/" + object.GetNamespace() + "/" + object.GetName(), true
	}

	if !kyvernopolicy.IsClusterScopedPolicy(doc) &&
		!kyvernopolicy.IsClusterMutatingPolicy(doc) && !kyvernopolicy.IsPolicyException(doc) {
		return "", false
	}

	name := object.GetName()
	if kyvernopolicy.IsPolicyException(doc) {
		name = object.GetNamespace() + "/" + name
	}

	return object.GetKind() + "/" + name, true
}

// sharedClusterPolicies collects the cluster-scoped Kyverno policies —
// ClusterPolicy, ValidatingPolicy and MutatingPolicy — rendered across every kustomization's
// output. A cluster-scoped policy governs every namespace once applied, so it
// applies to documents whichever kustomization delivers them: a policy shipped by
// an infrastructure layer must still catch a workload in an apps layer. A
// PolicyException reaches as far as the policy it names, so it is collected too.
//
// When two outputs render a policy of the same kind and name, the first output
// (in the order given) supplies it. A policy that does not decode is left out:
// the kustomization that renders it fails on it in its own evaluation, so the
// run cannot report clean.
func sharedClusterPolicies(outputs []admittedOutput) []kyvernoPolicyDocument {
	seen := map[string]struct{}{}

	var shared []kyvernoPolicyDocument

	for _, output := range outputs {
		for _, doc := range decodeDocuments(output.data) {
			key, ok := clusterPolicyKey(doc)
			if !ok {
				continue
			}

			if _, found := seen[key]; found {
				continue
			}

			entry, err := decodeKyvernoPolicyDocument(doc)
			if err != nil {
				continue
			}

			entry.key = key
			seen[key] = struct{}{}

			shared = append(shared, entry)
		}
	}

	return shared
}

// addSharedClusterPolicies adds every shared cluster-scoped policy and exception
// that docs does not render itself, so a kustomization's own copy always wins and no
// policy is applied twice.
func (s *kyvernoSplit) addSharedClusterPolicies(
	docs []map[string]any,
	shared []kyvernoPolicyDocument,
) {
	if len(shared) == 0 {
		return
	}

	own := map[string]struct{}{}

	for _, doc := range docs {
		if key, ok := clusterPolicyKey(doc); ok {
			own[key] = struct{}{}
		}
	}

	for _, policy := range shared {
		if _, rendered := own[policy.key]; !rendered {
			s.addPolicy(policy)
		}
	}
}

func (s *kyvernoSplit) addPolicy(policy kyvernoPolicyDocument) {
	switch {
	case policy.classic != nil:
		s.policies = append(s.policies, policy.classic)
	case policy.cel != nil:
		s.celPolicies = append(s.celPolicies, policy.cel)
	case policy.unapplied != nil:
		s.unapplied = append(s.unapplied, policy.unapplied)
	case policy.exception != nil:
		s.exceptions = append(s.exceptions, policy.exception)
	case policy.classicException != nil:
		s.classicExceptions = append(s.classicExceptions, policy.classicException)
	}
}

// kyvernoSplit is a document stream separated into the Kyverno policies it
// carries and the documents to evaluate against them.
type kyvernoSplit struct {
	policies    []kyvernov1.PolicyInterface
	celPolicies []policiesv1beta1.ValidatingPolicyLike
	// exceptions exempt documents from celPolicies.
	exceptions        []*policiesv1beta1.PolicyException
	classicExceptions []*kyvernov2.PolicyException
	// unapplied holds the mutating policies that are not applied offline.
	unapplied []map[string]any
	targets   []map[string]any
}

// celEngine returns an engine for the CEL policies and the exceptions from them.
func (s *kyvernoSplit) celEngine(
	namespaces []map[string]any,
) (*kyvernopolicy.CELEngine, error) {
	engine, err := kyvernopolicy.NewCELEngine(s.celPolicies, namespaces, s.exceptions...)
	if err != nil {
		return nil, fmt.Errorf("prepare ValidatingPolicies: %w", err)
	}

	return engine, nil
}

// splitKyvernoPolicies separates the Kyverno policies in docs, classic and CEL,
// from the documents to evaluate against them, dropping skipped kinds from the
// latter. A policy may govern who may write an exception, so an exception is one of
// those documents too.
func splitKyvernoPolicies(docs []map[string]any, skipKinds []string) (kyvernoSplit, error) {
	var split kyvernoSplit

	for _, doc := range docs {
		policy, err := decodeKyvernoPolicyDocument(doc)
		if err != nil {
			return kyvernoSplit{}, err
		}

		split.addPolicy(policy)

		if policy.classic != nil || policy.cel != nil {
			continue
		}

		if kind, _ := doc["kind"].(string); slices.Contains(skipKinds, kind) {
			continue
		}

		split.targets = append(split.targets, doc)
	}

	return split, nil
}

// describeKyvernoViolation renders a violation with its policy, rule, the
// offending document's identity and the source, plus the HelmRelease layer when
// attribution knows it — the same shape CEL and kubeconform failures use. The
// outcome is named so a warning says why it did not fail validation.
func describeKyvernoViolation(
	violation kyvernopolicy.Violation,
	doc map[string]any,
	source string,
	attribution map[string]string,
) string {
	outcome := "failed"

	switch {
	case violation.Unsupported:
		outcome = "not evaluable offline"
	case violation.Error:
		outcome = "errored"
	case !violation.Blocking:
		outcome = "failed (audit)"
	}

	subject := "document"

	identity := documentIdentityFromObject(doc)
	if identity != "" {
		subject = identity
	}

	// A CEL ValidatingPolicy's validations carry no rule name.
	rule := ""
	if violation.Rule != "" {
		rule = fmt.Sprintf(" rule %q", violation.Rule)
	}

	described := fmt.Sprintf(
		"policy %q%s %s for %s (in %s): %s",
		violation.Policy, rule, outcome, subject, source, violation.Message,
	)

	if layer := attribution[identity]; identity != "" && layer != "" {
		described += " (from " + layer + ")"
	}

	return described
}
