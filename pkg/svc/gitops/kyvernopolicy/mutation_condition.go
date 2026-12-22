package kyvernopolicy

import (
	"fmt"
	"slices"

	celast "cel.dev/cel-go/common/ast"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
)

// conditionInputs is what the match conditions of a policy read.
type conditionInputs struct {
	// unavailable is request data the offline evaluation leaves empty.
	unavailable bool
	requester   bool
	object      bool
}

// unknownCondition explains which input of the match conditions is not available
// offline, or returns an empty string when all of them are.
func unknownCondition(
	conditions []admissionregistrationv1.MatchCondition, state *mutationState,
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
		parsed, issues := parser.Parse(condition.Expression)
		if issues != nil && issues.Err() != nil {
			inputs.unavailable = true

			continue
		}

		identifiers := celast.MatchDescendants(
			celast.NavigateAST(parsed.NativeRep()), celast.KindMatcher(celast.IdentKind),
		)
		for _, identifier := range identifiers {
			inputs.add(identifier)
		}
	}

	return inputs, nil
}

// add records what identifier reads.
func (i *conditionInputs) add(identifier celast.NavigableExpr) {
	switch identifier.AsIdent() {
	case "authorizer", ".authorizer":
		i.unavailable = true
	case "object", ".object":
		i.object = true
	case "request", ".request":
		i.addRequest(selectedPath(identifier))
	}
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
	case "kind", "name", "namespace", "operation", "oldObject", "dryRun":
	case "object":
		i.object = true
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
