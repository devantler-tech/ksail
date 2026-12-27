package kyvernopolicy

import (
	"context"
	"fmt"
	"slices"
	"strings"

	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	vpolengine "github.com/kyverno/kyverno/pkg/cel/policies/vpol/engine"
	engineapi "github.com/kyverno/kyverno/pkg/engine/api"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const kindPolicyException = "PolicyException"

// IsPolicyException reports whether doc is a PolicyException of the CEL-based
// policies. The kyverno.io PolicyException of the classic policies is another
// type, which this package does not apply.
func IsPolicyException(doc map[string]any) bool {
	apiVersion, _ := doc["apiVersion"].(string)
	group, version, found := strings.Cut(apiVersion, "/")

	return found && group == celPolicyGroup && isCELPolicyVersion(version) &&
		doc["kind"] == kindPolicyException
}

// DecodePolicyException converts a document for which IsPolicyException is true
// into a typed exception. A document that does not decode is an error.
func DecodePolicyException(doc map[string]any) (*policiesv1beta1.PolicyException, error) {
	if !IsPolicyException(doc) {
		return nil, fmt.Errorf("%w: not a policies.kyverno.io PolicyException", errDecodePolicy)
	}

	exception := &policiesv1beta1.PolicyException{}

	err := decodeInto(doc, exception)
	if err != nil {
		return nil, err
	}

	return exception, nil
}

// celException is an exception from one policy, with what each of its match
// conditions reads.
type celException struct {
	*policiesv1beta1.PolicyException

	reads []conditionInputs
}

// exceptionsFrom returns the exceptions that name policy. A cluster compares only
// the name and the kind, and ignores an exception that has expired.
func (c celPolicyCompiler) exceptionsFrom(
	policy policiesv1beta1.ValidatingPolicyLike,
) ([]celException, error) {
	var bound []celException

	for _, exception := range c.exceptions {
		if exception.IsExpired() || !slices.ContainsFunc(
			exception.Spec.PolicyRefs,
			func(ref policiesv1beta1.PolicyRef) bool {
				return ref.Name == policy.GetName() && ref.Kind == policy.GetKind()
			},
		) {
			continue
		}

		entry := celException{PolicyException: exception}

		for _, condition := range exception.Spec.MatchConditions {
			var reads conditionInputs

			err := reads.readExpression(c.parser, condition.Expression)
			if err != nil {
				return nil, fmt.Errorf(
					"parse condition %q of PolicyException %s: %w",
					condition.Name, exceptionName(exception), err,
				)
			}

			entry.reads = append(entry.reads, reads)
		}

		bound = append(bound, entry)
	}

	return bound, nil
}

// decide returns the exception with only the conditions that can be evaluated
// offline when missing is what is unknown, and why another one cannot be. The
// reason is empty when that is the whole exception. When the rest of the
// conditions select a document, the exception may exempt it; when they do not, it
// certainly does not.
func (x celException) decide(missing conditionInputs) (*policiesv1beta1.PolicyException, string) {
	known := x.DeepCopy()
	known.Spec.MatchConditions = nil

	reason := ""

	for index, condition := range x.Spec.MatchConditions {
		unknown := x.reads[index].unknownForException(missing)
		if unknown == "" {
			known.Spec.MatchConditions = append(known.Spec.MatchConditions, condition)
		} else if reason == "" {
			reason = unknown
		}
	}

	if reason != "" {
		// Whether it exempts at all is the question, not what it still allows.
		known.Spec.Images, known.Spec.AllowedValues = nil, nil
	}

	return known, reason
}

// unknownForException explains why a condition that reads i cannot be evaluated
// offline when missing is unknown, or returns an empty string when it can be.
func (i *conditionInputs) unknownForException(missing conditionInputs) string {
	switch {
	case i.lookup:
		return "looks something up in the cluster, a registry or the network"
	case i.unavailable:
		return "reads data that is unknown offline"
	case i.requester && missing.requester:
		return "reads the requester, which is unknown offline"
	case i.namespace && missing.namespace:
		return "reads the namespace, which the object does not declare"
	case i.namespaceObject && missing.namespaceObject:
		return "reads the labels of a Namespace that are unknown offline"
	default:
		return ""
	}
}

// celEvaluator evaluates one policy with the exceptions that can be decided, and
// holds the ones that cannot.
type celEvaluator struct {
	engine    vpolengine.Engine
	undecided []undecidedException
}

// undecidedException is an exception that cannot be decided offline. Its engine
// exempts the documents that the exception may exempt.
type undecidedException struct {
	name, reason string
	engine       vpolengine.Engine
}

// evaluator returns what evaluates entry's policy when missing is unknown. Most
// policies have no exception that reads something missing, so theirs is compiled
// only once.
func (c celPolicyCompiler) evaluator(
	entry compiledCELPolicy,
	missing conditionInputs,
) (celEvaluator, error) {
	if cached, found := entry.evaluators[missing]; found {
		return cached, nil
	}

	var (
		evaluator celEvaluator
		decided   []*policiesv1beta1.PolicyException
	)

	for _, exception := range entry.exceptions {
		known, reason := exception.decide(missing)
		if reason == "" {
			decided = append(decided, known)

			continue
		}

		engine, err := c.engine(entry.policy, known)
		if err != nil {
			return celEvaluator{}, err
		}

		evaluator.undecided = append(evaluator.undecided, undecidedException{
			name: exceptionName(known), reason: reason, engine: engine,
		})
	}

	engine, err := c.engine(entry.policy, decided...)
	if err != nil {
		return celEvaluator{}, err
	}

	evaluator.engine = engine
	entry.evaluators[missing] = evaluator

	return evaluator, nil
}

// engine compiles policy with exceptions. A cluster does not enforce a policy
// when either does not compile, so both are an error.
func (c celPolicyCompiler) engine(
	policy policiesv1beta1.ValidatingPolicyLike,
	exceptions ...*policiesv1beta1.PolicyException,
) (vpolengine.Engine, error) {
	provider, err := vpolengine.NewProvider(
		c.compiler, []policiesv1beta1.ValidatingPolicyLike{policy}, exceptions,
	)
	if err == nil {
		return vpolengine.NewEngine(provider, c.resolve, c.matcher), nil
	}

	if len(exceptions) == 0 {
		return nil, fmt.Errorf("compile %s: %w", celPolicyName(policy), err)
	}

	return nil, fmt.Errorf(
		"compile %s with PolicyException %s: %w",
		celPolicyName(policy), exceptionNames(exceptions), err,
	)
}

// evaluatePolicy applies one policy and its exceptions to resource. A failure
// that an undecided exception may exempt is reported as Unsupported: it is not
// known to be a failure, and it is not exempt either.
func (e *CELEngine) evaluatePolicy(
	ctx context.Context,
	entry compiledCELPolicy,
	resource *unstructured.Unstructured,
	identity *Identity,
) ([]Violation, error) {
	evaluator, err := e.compiler.evaluator(entry, e.missingInputs(entry, resource, identity))
	if err != nil {
		return nil, err
	}

	violations, err := handleCEL(ctx, evaluator.engine, entry.policy, resource, identity)
	if err != nil || len(violations) == 0 || isExempt(violations) {
		return violations, err
	}

	for _, exception := range evaluator.undecided {
		found, err := handleCEL(ctx, exception.engine, entry.policy, resource, identity)
		if err != nil {
			return nil, err
		}

		if !isExempt(found) {
			continue
		}

		for index := range violations {
			violations[index] = Violation{
				Policy: violations[index].Policy,
				Rule:   violations[index].Rule,
				Message: fmt.Sprintf(
					"PolicyException %s may exempt it, but a condition of it %s; "+
						"without the exception: %s",
					exception.name, exception.reason, violations[index].Message,
				),
				Unsupported: true,
			}
		}

		break
	}

	return violations, nil
}

// handleCEL evaluates policy, compiled in engine, for the creation of resource.
func handleCEL(
	ctx context.Context,
	engine vpolengine.Engine,
	policy policiesv1beta1.ValidatingPolicyLike,
	resource *unstructured.Unstructured,
	identity *Identity,
) ([]Violation, error) {
	response, err := engine.Handle(ctx, admissionRequest(resource, identity), nil)
	if err != nil {
		return nil, fmt.Errorf("evaluate %s: %w", celPolicyName(policy), err)
	}

	var violations []Violation

	for _, result := range response.Policies {
		violations = append(violations, collectCEL(policy, result.Rules)...)
	}

	return violations, nil
}

// missingInputs returns what the exceptions from entry's policy read that is
// unknown for resource.
func (e *CELEngine) missingInputs(
	entry compiledCELPolicy,
	resource *unstructured.Unstructured,
	identity *Identity,
) conditionInputs {
	namespaceKnown := requestNamespaceKnown(*resource)
	labelsKnown := namespaceKnown

	if namespace := resource.GetNamespace(); namespace != "" {
		_, labelsKnown = e.namespaces[namespace]
	}

	var missing conditionInputs

	for _, exception := range entry.exceptions {
		for _, reads := range exception.reads {
			missing.requester = missing.requester || reads.requester && identity == nil
			missing.namespace = missing.namespace || reads.namespace && !namespaceKnown
			missing.namespaceObject = missing.namespaceObject ||
				reads.namespaceObject && !labelsKnown
		}
	}

	return missing
}

func isExempt(violations []Violation) bool {
	return slices.ContainsFunc(violations, func(violation Violation) bool {
		return violation.ExemptedBy != ""
	})
}

// exemptingNames returns the names of the exceptions that rule was skipped for, or
// an empty string when there are none.
func exemptingNames(rule *engineapi.RuleResponse) string {
	applied := rule.Exceptions()
	exceptions := make([]*policiesv1beta1.PolicyException, 0, len(applied))

	for _, exception := range applied {
		exceptions = append(exceptions, exception.AsCELException())
	}

	return exceptionNames(exceptions)
}

func exceptionNames(exceptions []*policiesv1beta1.PolicyException) string {
	names := make([]string, 0, len(exceptions))
	for _, exception := range exceptions {
		names = append(names, exceptionName(exception))
	}

	return strings.Join(names, ", ")
}

// exceptionName returns the exception's name, prefixed with its namespace when it
// declares one.
func exceptionName(exception *policiesv1beta1.PolicyException) string {
	if exception.GetNamespace() == "" {
		return exception.GetName()
	}

	return exception.GetNamespace() + "/" + exception.GetName()
}
