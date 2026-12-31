package kyvernopolicy_test

import (
	"strings"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/svc/gitops/kyvernopolicy"
	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
)

// settingsException exempts ConfigMaps from require-team-label; its spec ends
// open, so a case can add match conditions or another field.
const settingsException = `
apiVersion: policies.kyverno.io/v1
kind: PolicyException
metadata:
  name: settings
  namespace: kyverno
spec:
  policyRefs:
  - name: require-team-label
    kind: ValidatingPolicy
`

// whenAll is settingsException limited to the documents all expressions select.
func whenAll(expressions ...string) string {
	conditions := make([]string, 0, len(expressions))
	for index, expression := range expressions {
		conditions = append(
			conditions,
			sprintf("  - {name: condition-%d, expression: %q}\n", index, expression),
		)
	}

	return settingsException + "  matchConditions:\n" + strings.Join(conditions, "")
}

func policyException(t *testing.T, content string) *policiesv1beta1.PolicyException {
	t.Helper()

	doc := decodeYAML(t, content)
	require.True(t, kyvernopolicy.IsPolicyException(doc))

	decoded, err := kyvernopolicy.DecodePolicyException(doc)
	require.NoError(t, err)

	return decoded
}

// exceptionCase is one exception from the enforcing require-team-label policy,
// and the ConfigMap without a team label that it is evaluated for.
type exceptionCase struct {
	exception  string
	doc        map[string]any
	namespaces []map[string]any
	identity   *kyvernopolicy.Identity
}

// evaluate returns what the policy reports for the case's document.
func (c exceptionCase) evaluate(
	t *testing.T,
	policy policiesv1beta1.ValidatingPolicyLike,
) []kyvernopolicy.Violation {
	t.Helper()

	engine, err := kyvernopolicy.NewCELEngine(
		[]policiesv1beta1.ValidatingPolicyLike{policy},
		c.namespaces,
		policyException(t, c.exception),
	)
	require.NoError(t, err)

	doc := c.doc
	if doc == nil {
		doc = configMap("default", nil)
	}

	violations, err := engine.EvaluateAs(t.Context(), doc, c.identity)
	require.NoError(t, err)

	return violations
}

// undeclaredConfigMap is a ConfigMap whose document declares no namespace.
func undeclaredConfigMap() map[string]any {
	doc := configMap("", nil)
	delete(doc["metadata"].(map[string]any), "namespace") //nolint:forcetypeassert // Built above.

	return doc
}

func labelledNamespace(name string, labels map[string]any) map[string]any {
	return map[string]any{
		"apiVersion": "v1", "kind": "Namespace",
		"metadata": map[string]any{"name": name, "labels": labels},
	}
}

func TestIsPolicyException(t *testing.T) {
	t.Parallel()

	for _, testCase := range []struct {
		apiVersion, kind string
		want             bool
	}{
		{"policies.kyverno.io/v1", "PolicyException", true},
		{"policies.kyverno.io/v1beta1", "PolicyException", true},
		{"policies.kyverno.io/v1alpha1", "PolicyException", true},
		{"policies.kyverno.io/v2", "PolicyException", false},
		{"policies.kyverno.io/v1", "ValidatingPolicy", false},
		// The exception of the classic policies is another type.
		{"kyverno.io/v2", "PolicyException", false},
	} {
		doc := map[string]any{"apiVersion": testCase.apiVersion, "kind": testCase.kind}
		assert.Equal(t, testCase.want, kyvernopolicy.IsPolicyException(doc),
			"%s %s", testCase.apiVersion, testCase.kind)

		_, err := kyvernopolicy.DecodePolicyException(doc)
		assert.Equal(t, testCase.want, err == nil, "%s %s", testCase.apiVersion, testCase.kind)
	}
}

// An exception that names the policy and whose conditions are true exempts the
// document, and the result says which exception did.
func TestCELEvaluate_ExceptionExemptsMatchingDocument(t *testing.T) {
	t.Parallel()

	for name, testCase := range map[string]exceptionCase{
		"no conditions":       {exception: settingsException},
		"object name":         {exception: whenAll("object.metadata.name == 'settings'")},
		"every condition":     {exception: whenAll("has(object.metadata)", "object.kind == 'ConfigMap'")},
		"declared namespace":  {exception: whenAll("object.metadata.namespace == 'default'")},
		"namespace in object": {exception: whenAll("request.namespace == 'default'")},
		"known requester": {
			exception: whenAll("request.userInfo.username == 'flux'"),
			identity:  &kyvernopolicy.Identity{Username: "flux"},
		},
		"labels of a rendered Namespace": {
			exception: whenAll("namespaceObject.metadata.labels['tier'] == 'infra'"),
			namespaces: []map[string]any{
				labelledNamespace("default", map[string]any{"tier": "infra"}),
			},
		},
		"not expired yet":    {exception: settingsException + "  expiresAt: \"2999-01-01T00:00:00Z\"\n"},
		"reported as pass":   {exception: settingsException + "  reportResult: pass\n"},
		"variable name http": {exception: whenAll("['settings'].exists(http, http == object.metadata.name)")},
	} {
		violations := testCase.evaluate(t, requireTeamCEL(t, "v1", "Deny"))
		require.Len(t, violations, 1, name)
		assert.Equal(t, "require-team-label", violations[0].Policy, name)
		assert.Equal(t, "kyverno/settings", violations[0].ExemptedBy, name)
		assert.False(t, violations[0].Blocking, name)
		assert.False(t, violations[0].Unsupported, name)
	}
}

// An exception that names something else, or a condition of which is false,
// leaves the failure as blocking as it is without the exception.
func TestCELEvaluate_ExceptionForSomethingElseDoesNotExempt(t *testing.T) {
	t.Parallel()

	const named = "metadata:\n  name: settings\nspec:\n  policyRefs:\n"

	const exception = "apiVersion: policies.kyverno.io/v1\nkind: PolicyException\n" + named

	for name, testCase := range map[string]exceptionCase{
		"another policy": {
			exception: exception + "  - {name: other, kind: ValidatingPolicy}\n",
		},
		"another kind of policy": {
			exception: exception + "  - {name: require-team-label, kind: NamespacedValidatingPolicy}\n",
		},
		"another object": {exception: whenAll("object.metadata.name == 'other'")},
		"one condition is false": {
			exception: whenAll("object.metadata.name == 'settings'", "object.kind == 'Secret'"),
		},
		"expired": {exception: settingsException + "  expiresAt: \"2020-01-01T00:00:00Z\"\n"},
		"another object, and a condition that cannot be evaluated": {
			exception: whenAll(
				"object.metadata.name == 'other'",
				"resource.Get('v1', 'configmaps', 'kyverno', 'exempt').data.all == 'true'",
			),
		},
		"another requester": {
			exception: whenAll("request.userInfo.username == 'admin'"),
			identity:  &kyvernopolicy.Identity{Username: "flux"},
		},
		"another Namespace label": {
			exception: whenAll("namespaceObject.metadata.labels['tier'] == 'infra'"),
			namespaces: []map[string]any{
				labelledNamespace("default", map[string]any{"tier": "apps"}),
			},
		},
	} {
		violations := testCase.evaluate(t, requireTeamCEL(t, "v1", "Deny"))
		require.Len(t, violations, 1, name)
		assert.Empty(t, violations[0].ExemptedBy, name)
		assert.True(t, violations[0].Blocking, name)
		assert.False(t, violations[0].Unsupported, name)
		assert.Contains(t, violations[0].Message, "label team is required", name)
	}
}

// undecidableExceptions are exceptions with a condition whose input is unknown
// offline.
func undecidableExceptions() map[string]exceptionCase {
	return map[string]exceptionCase{
		"network request": {exception: whenAll("http.Get('http://127.0.0.1:1/').ok == true")},
		"cluster lookup": {
			exception: whenAll(
				"resource.Get('v1', 'configmaps', 'kyverno', 'exempt').data.all == 'true'",
			),
		},
		"global context": {exception: whenAll("globalContext.Get('exempt', '') == 'true'")},
		"image registry": {exception: whenAll("image.GetMetadata('nginx').image != ''")},
		"unknown requester": {
			exception: whenAll("request.userInfo.username == 'flux'"),
		},
		"roles of the requester": {
			exception: whenAll("request.userInfo.extra.size() == 0"),
			identity:  &kyvernopolicy.Identity{Username: "flux"},
		},
		"undeclared namespace": {
			exception: whenAll("object.metadata.namespace == 'default'"),
			doc:       undeclaredConfigMap(),
		},
		"Namespace that is not rendered": {
			exception: whenAll("namespaceObject.metadata.labels['tier'] == 'infra'"),
		},
		"Namespace annotations": {
			exception:  whenAll("!has(namespaceObject.metadata.annotations)"),
			namespaces: []map[string]any{labelledNamespace("default", map[string]any{})},
		},
		"with a condition that is true": {
			exception: whenAll(
				"object.metadata.name == 'settings'", "request.userInfo.username == 'flux'",
			),
		},
	}
}

// An exception that cannot be decided offline never exempts silently, whatever
// the policy does on errors: the failure becomes a warning that names it.
func TestCELEvaluate_UndecidableExceptionIsUnsupported(t *testing.T) {
	t.Parallel()

	for _, failurePolicy := range []admissionregistrationv1.FailurePolicyType{
		admissionregistrationv1.Fail, admissionregistrationv1.Ignore,
	} {
		for name, testCase := range undecidableExceptions() {
			policy := requireTeamCEL(t, "v1", "Deny")
			policy.GetValidatingPolicySpec().FailurePolicy = &failurePolicy

			violations := testCase.evaluate(t, policy)
			require.Len(t, violations, 1, name)
			assert.Empty(t, violations[0].ExemptedBy, name)
			assert.True(t, violations[0].Unsupported, name)
			assert.False(t, violations[0].Blocking, name)
			assert.Contains(t, violations[0].Message, "PolicyException kyverno/settings", name)
			assert.Contains(t, violations[0].Message, "label team is required", name)
		}
	}
}

// A document that meets the policy needs no exception, so one that cannot be
// decided is not worth a warning.
func TestCELEvaluate_UndecidableExceptionIsIgnoredWhenThePolicyPasses(t *testing.T) {
	t.Parallel()

	for name, testCase := range undecidableExceptions() {
		if testCase.doc == nil {
			testCase.doc = configMap("default", nil)
		}

		//nolint:forcetypeassert // The documents of this file have metadata.
		testCase.doc["metadata"].(map[string]any)["labels"] = map[string]any{"team": "platform"}

		assert.Empty(t, testCase.evaluate(t, requireTeamCEL(t, "v1", "Deny")), name)
	}
}

// An exception of a namespaced policy names its kind.
func TestCELEvaluate_ExceptionExemptsFromNamespacedPolicy(t *testing.T) {
	t.Parallel()

	violations := exceptionCase{
		exception: `
apiVersion: policies.kyverno.io/v1
kind: PolicyException
metadata:
  name: settings
  namespace: apps
spec:
  policyRefs:
  - name: require-team-label
    kind: NamespacedValidatingPolicy
`,
		doc: configMap("apps", nil),
	}.evaluate(t, validatingPolicy(t, namespacedRequireTeam))
	require.Len(t, violations, 1)
	assert.Equal(t, "apps/settings", violations[0].ExemptedBy)
}

// allowedValuesPolicy denies ConfigMaps with a mode, or several joined with a plus
// sign, that no exception allows.
const allowedValuesPolicy = `
apiVersion: policies.kyverno.io/v1
kind: ValidatingPolicy
metadata:
  name: require-team-label
spec:
  validationActions: [Deny]
  matchConstraints:
    resourceRules:
    - apiGroups: [""]
      apiVersions: ["v1"]
      operations: ["CREATE"]
      resources: ["configmaps"]
  validations:
  - expression: "object.data.mode.split('+').all(mode, mode == 'strict' || mode in exceptions.allowedValues)"
    message: "mode is not allowed"
`

// An exception that only allows some values leaves the rest to the policy.
func TestCELEvaluate_ExceptionAllowsOnlyItsValues(t *testing.T) {
	t.Parallel()

	for mode, wantBlocking := range map[string]bool{"relaxed": false, "off": true} {
		violations := exceptionCase{
			exception: settingsException + "  allowedValues: [relaxed]\n",
			doc:       configMapWithData("default", map[string]any{"mode": mode}),
		}.evaluate(t, validatingPolicy(t, allowedValuesPolicy))

		if !wantBlocking {
			assert.Empty(t, violations, mode)

			continue
		}

		require.Len(t, violations, 1, mode)
		assert.True(t, violations[0].Blocking, mode)
		assert.Empty(t, violations[0].ExemptedBy, mode)
	}
}

// partialCase is a ConfigMap with mode, and exceptions from policy that allow only
// some values. wantUnsupported names the ones that may let it pass.
type partialCase struct {
	mode, policy    string
	exceptions      []string
	wantUnsupported []string
}

// undecidablePartialExceptions are exceptions that allow only some values and have
// a condition that cannot be decided offline.
func undecidablePartialExceptions() map[string]partialCase {
	const undecidable = "request.userInfo.username == 'flux'"

	allowing := func(name, value string, expressions ...string) string {
		return strings.Replace(whenAll(expressions...), "name: settings", "name: "+name, 1) +
			"  allowedValues: ['" + value + "']\n"
	}
	relaxed := allowing("settings", "relaxed", undecidable)
	off := allowing("second", "off", undecidable)

	return map[string]partialCase{
		"allowed value": {
			mode: "relaxed", policy: allowedValuesPolicy, exceptions: []string{relaxed},
			wantUnsupported: []string{"kyverno/settings"},
		},
		"another value": {
			mode: "off", policy: allowedValuesPolicy, exceptions: []string{relaxed},
		},
		"allowed value, for another object": {
			mode: "relaxed", policy: allowedValuesPolicy,
			exceptions: []string{
				allowing("settings", "relaxed", undecidable, "object.metadata.name == 'other'"),
			},
		},
		"values that only two exceptions together allow": {
			mode: "relaxed+off", policy: allowedValuesPolicy, exceptions: []string{relaxed, off},
			wantUnsupported: []string{"kyverno/settings", "kyverno/second"},
		},
		"values that a decided and an undecided exception together allow": {
			mode: "relaxed+off", policy: allowedValuesPolicy,
			exceptions: []string{
				allowing("settings", "relaxed", "object.metadata.name == 'settings'"), off,
			},
			wantUnsupported: []string{"kyverno/second"},
		},
		"allowed value, and then an error that the policy ignores": {
			mode: "relaxed", exceptions: []string{relaxed},
			policy: strings.Replace(
				allowedValuesPolicy, "spec:\n", "spec:\n  failurePolicy: Ignore\n", 1,
			) + "  - expression: \"object.data.missing == 'x'\"\n",
			wantUnsupported: []string{"kyverno/settings"},
		},
	}
}

// What an exception allows still counts when one of its conditions cannot be
// decided offline: a value that it does not allow fails with or without it.
func TestCELEvaluate_UndecidableExceptionAllowsOnlyItsValues(t *testing.T) {
	t.Parallel()

	for name, testCase := range undecidablePartialExceptions() {
		exceptions := make([]*policiesv1beta1.PolicyException, 0, len(testCase.exceptions))
		for _, content := range testCase.exceptions {
			exceptions = append(exceptions, policyException(t, content))
		}

		engine, err := kyvernopolicy.NewCELEngine(
			[]policiesv1beta1.ValidatingPolicyLike{validatingPolicy(t, testCase.policy)},
			nil, exceptions...,
		)
		require.NoError(t, err, name)

		violations, err := engine.Evaluate(
			t.Context(), configMapWithData("default", map[string]any{"mode": testCase.mode}),
		)
		require.NoError(t, err, name)
		require.Len(t, violations, 1, name)
		assert.Empty(t, violations[0].ExemptedBy, name)
		assert.Equal(t, len(testCase.wantUnsupported) > 0, violations[0].Unsupported, name)
		assert.Equal(t, len(testCase.wantUnsupported) == 0, violations[0].Blocking, name)

		for _, exception := range testCase.wantUnsupported {
			assert.Contains(t, violations[0].Message, "PolicyException "+exception, name)
		}
	}
}

// A cluster does not enforce a policy when the conditions of its exception do
// not compile, so that is an error, as it is for the policy itself.
func TestNewCELEngine_UncompilableExceptionIsAnError(t *testing.T) {
	t.Parallel()

	for _, expression := range []string{
		"object.metadata.name ==",
		"1 + 'a' == 2",
		// Unknown offline, but it does not compile whatever the value is.
		"request.uid == 1",
	} {
		exception := policyException(t, whenAll(expression))

		_, err := kyvernopolicy.NewCELEngine(
			[]policiesv1beta1.ValidatingPolicyLike{requireTeamCEL(t, "v1", "Deny")}, nil, exception,
		)
		require.ErrorContains(t, err, "kyverno/settings", expression)
	}
}
