package kyvernopolicy

import (
	"fmt"
	"slices"
	"strings"

	"cel.dev/cel-go/cel"
	celast "cel.dev/cel-go/common/ast"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
)

// conditionInputs is what the match conditions of a policy read.
type conditionInputs struct {
	// unavailable is request data the offline evaluation leaves empty.
	unavailable bool
	requester   bool
	object      bool
	// namespace is the Namespace of the object, on its own or in a larger value.
	namespace bool
	// lookup and namespaceObject only exist for the exceptions of CEL policies.
	// lookup is a library that asks the cluster, a registry or the network.
	lookup bool
	// namespaceObject is the name or the labels of the Namespace of the object.
	namespaceObject bool
}

// unknownCondition explains which input of the match conditions is not available
// offline, or returns an empty string when all of them are.
func unknownCondition(
	conditions []admissionregistrationv1.MatchCondition,
	state *mutationState,
	namespaceKnown bool,
) (string, error) {
	inputs, err := readConditionInputs(conditions)
	if err != nil {
		return "", err
	}

	switch {
	case inputs.unavailable:
		return "a condition reads request data that is unknown offline", nil
	case state.admissionInfo == nil && inputs.requester:
		return "a condition reads the requester, which is unknown offline", nil
	case !namespaceKnown && inputs.namespace:
		return "a condition reads the namespace, which the object does not declare", nil
	case state.uncertain && inputs.object:
		return "a condition reads the object, which an earlier mutation that cannot be " +
			"evaluated offline may change", nil
	default:
		return "", nil
	}
}

func readConditionInputs(
	conditions []admissionregistrationv1.MatchCondition,
) (conditionInputs, error) {
	var inputs conditionInputs

	parser, err := newIdentifierParser()
	if err != nil {
		return inputs, fmt.Errorf("prepare match condition parser: %w", err)
	}

	for _, condition := range conditions {
		if inputs.readExpression(parser, condition.Expression) != nil {
			inputs.unavailable = true
		}
	}

	return inputs, nil
}

// readExpression records what expression reads. One that does not parse is an error.
func (i *conditionInputs) readExpression(parser *cel.Env, expression string) error {
	parsed, issues := parser.Parse(expression)
	if issues != nil && issues.Err() != nil {
		return issues.Err() //nolint:wrapcheck // The callers know which condition it is.
	}

	identifiers := celast.MatchDescendants(
		celast.NavigateAST(parsed.NativeRep()), celast.KindMatcher(celast.IdentKind),
	)
	for _, identifier := range identifiers {
		if !boundLocally(identifier) {
			i.add(identifier)
		}
	}

	return nil
}

// boundLocally reports whether identifier names a variable of an enclosing
// comprehension, such as r in items.exists(r, r == 'a'), and not an admission input. The
// range and the initial value of a comprehension are outside that variable's scope.
func boundLocally(identifier celast.NavigableExpr) bool {
	child := identifier

	for {
		parent, found := child.Parent()
		if !found {
			return false
		}

		if parent.Kind() == celast.ComprehensionKind &&
			slices.Contains(variablesIn(parent.AsComprehension(), child), identifier.AsIdent()) {
			return true
		}

		child = parent
	}
}

// variablesIn returns the variables of loop that part, one of its operands, can read.
func variablesIn(loop celast.ComprehensionExpr, part celast.Expr) []string {
	switch part.ID() {
	case loop.IterRange().ID(), loop.AccuInit().ID():
		return nil
	case loop.Result().ID():
		return []string{loop.AccuVar()}
	default:
		return []string{loop.AccuVar(), loop.IterVar(), loop.IterVar2()}
	}
}

// add records what identifier reads.
func (i *conditionInputs) add(identifier celast.NavigableExpr) {
	switch strings.TrimPrefix(identifier.AsIdent(), ".") {
	case "authorizer":
		i.unavailable = true
	case "object":
		i.addObject(selectedPath(identifier))
	case "request":
		i.addRequest(selectedPath(identifier))
	case namespaceObjectVariable:
		i.addNamespaceObject(selectedPath(identifier))
	case httpLibrary, "resource", "globalContext", "image":
		i.lookup = true
	}
}

// addNamespaceObject records a read of the field at path of the object's Namespace.
// Offline only its name and labels are known.
func (i *conditionInputs) addNamespaceObject(path []string) {
	i.namespaceObject = true
	i.unavailable = i.unavailable || len(path) < 2 || path[0] != "metadata" ||
		(path[1] != "name" && path[1] != "labels")
}

// addObject records a read of the object's field at path. The object or its metadata used
// as a value can pass the Namespace on.
func (i *conditionInputs) addObject(path []string) {
	i.object = true
	i.namespace = i.namespace || len(path) == 0 ||
		(path[0] == "metadata" && (len(path) == 1 || path[1] == "namespace"))
}

// addRequest records a read of the request field at path. The evaluation leaves the
// request's resource, UID and options empty without saying so, so only the fields
// listed here count as known. Anything else, including the request used as a value
// that another expression may take apart, is unavailable.
func (i *conditionInputs) addRequest(path []string) {
	if len(path) == 0 {
		i.unavailable = true

		return
	}

	switch path[0] {
	case "kind", "name", "operation", "oldObject", "dryRun":
	case "namespace":
		i.namespace = true
	case "object":
		i.addObject(path[1:])
	case "userInfo":
		i.requester = true
		i.unavailable = i.unavailable || len(path) == 1 ||
			!slices.Contains([]string{"username", "groups"}, path[1])
	default:
		i.unavailable = true
	}
}

// selectedPath returns the fields selected from expr, whether plainly or as
// optional ones. Grouping leaves no trace in the syntax tree.
func selectedPath(expr celast.NavigableExpr) []string {
	var path []string

	for {
		parent, found := expr.Parent()
		if !found {
			return path
		}

		field, selected := selectedField(parent, expr)
		if !selected {
			return path
		}

		path = append(path, field)
		expr = parent
	}
}

// selectedField returns the field that parent selects from operand, with `.` or
// `.?`.
func selectedField(parent, operand celast.Expr) (string, bool) {
	if parent.Kind() == celast.SelectKind {
		return parent.AsSelect().FieldName(), true
	}

	if parent.Kind() != celast.CallKind {
		return "", false
	}

	call := parent.AsCall()
	args := call.Args()

	if call.FunctionName() != "_?._" || len(args) != 2 || args[0].ID() != operand.ID() ||
		args[1].Kind() != celast.LiteralKind {
		return "", false
	}

	field, isString := args[1].AsLiteral().Value().(string)

	return field, isString
}
