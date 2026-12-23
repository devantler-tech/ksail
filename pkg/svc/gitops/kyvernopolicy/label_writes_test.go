package kyvernopolicy_test

import (
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/svc/gitops/kyvernopolicy"
	kyvernov1 "github.com/kyverno/kyverno/api/kyverno/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"
)

const namespaceMutationFromConfigMap = `
apiVersion: kyverno.io/v1
kind: ClusterPolicy
metadata:
  name: from-configmap
spec:
  rules:
  - name: from-configmap
    match:
      any:
      - resources:
          kinds: [Namespace]
    context:
    - name: src
      configMap: {name: settings, namespace: default}
    mutate:
      %s
`

// A mutation that cannot be evaluated makes the labels unknown only when it may write
// them. Otherwise a rule that selects on a declared label must still be enforced.
func TestUnevaluatedMutationKeepsLabelsItCannotWrite(t *testing.T) {
	t.Parallel()

	for name, test := range map[string]struct {
		mutation string
		known    bool
	}{
		"annotation": {
			`patchStrategicMerge: {metadata: {annotations: {owner: "{{ src.data.owner }}"}}}`, true,
		},
		"label": {
			`patchStrategicMerge: {metadata: {labels: {owner: "{{ src.data.owner }}"}}}`, false,
		},
		"field named by a variable": {
			`patchStrategicMerge: {metadata: {"{{ src.data.field }}": {owner: me}}}`, false,
		},
		"metadata from a variable": {
			`patchStrategicMerge: {metadata: "{{ src.data.metadata }}"}`, false,
		},
		"replaced metadata": {
			`patchStrategicMerge: {metadata: {$patch: replace, name: "{{ src.data.name }}"}}`, false,
		},
		"patch of an annotation": {
			`patchesJson6902: '[{"op":"add","path":"/metadata/annotations/a","value":"{{ src.data.a }}"}]'`,
			true,
		},
		"patch at a variable path": {
			`patchesJson6902: '[{"op":"add","path":"{{ src.data.path }}","value":"a"}]'`, false,
		},
		"patch of the metadata": {
			`patchesJson6902: '[{"op":"replace","path":"/metadata","value":"{{ src.data.m }}"}]'`,
			false,
		},
		"annotations in a loop": {
			`foreach: [{list: src.data.items, ` +
				`patchStrategicMerge: {metadata: {annotations: {a: "{{ element }}"}}}}]`, true,
		},
		"variable field in a loop": {
			`foreach: [{list: src.data.items, ` +
				`patchStrategicMerge: {metadata: {"{{ element }}": {a: b}}}}]`, false,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			engine := kyvernopolicy.NewEngine([]kyvernov1.PolicyInterface{
				policy(t, sprintf(namespaceMutationFromConfigMap, test.mutation)),
			}, nil)

			assertLabelsKnown(t, engine, test.known)
		})
	}
}

// assertLabelsKnown admits a Namespace whose only mutation cannot be evaluated.
func assertLabelsKnown(t *testing.T, engine *kyvernopolicy.Engine, known bool) {
	t.Helper()

	var named []string

	admitted, err := engine.AdmitNamespaces(
		t.Context(),
		[]map[string]any{namespace("apps", map[string]any{"env": "prod"})},
		nil, nil,
		func(_ map[string]any, violation kyvernopolicy.Violation) {
			named = append(named, violation.Rule)
		},
	)
	require.NoError(t, err)
	assert.Equal(t, []string{"from-configmap"}, named)

	if !known {
		assert.Empty(t, admitted)

		return
	}

	require.Len(t, admitted, 1)
	assert.Equal(t, map[string]string{"env": "prod"}, labelsOf(t, admitted[0]))
}

// A MutatingPolicy is not applied offline, so a Namespace it may label has unknown labels.
func TestUnappliedMutatingPolicyMakesNamespaceLabelsUnknown(t *testing.T) {
	t.Parallel()

	const (
		constraints = `{resourceRules: [{apiGroups: [""], apiVersions: [v1], ` +
			`operations: [CREATE], resources: [%s]%s}]}`
		labels      = `Object{metadata: Object.metadata{labels: {"env": "prod"}}}`
		annotations = `Object{metadata: Object.metadata{annotations: {"env": "prod"}}}`
	)

	for name, test := range map[string]struct {
		constraints, expression, extra string
		known                          bool
	}{
		"labels":           {constraints: sprintf(constraints, "namespaces", ""), expression: labels},
		"every resource":   {constraints: sprintf(constraints, `"*"`, ""), expression: labels},
		"this Namespace":   {constraints: sprintf(constraints, "namespaces", ", resourceNames: [apps]"), expression: labels},
		"another resource": {constraints: sprintf(constraints, "pods", ""), expression: labels, known: true},
		"another Namespace": {
			constraints: sprintf(constraints, "namespaces", ", resourceNames: [web]"),
			expression:  labels, known: true,
		},
		"annotations": {
			constraints: sprintf(constraints, "namespaces", ""), expression: annotations, known: true,
		},
		"not at admission": {
			constraints: sprintf(constraints, "namespaces", ""), expression: labels,
			extra: "evaluation: {admission: {enabled: false}}", known: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			var doc map[string]any

			require.NoError(t, yaml.Unmarshal([]byte(sprintf(`
apiVersion: policies.kyverno.io/v1
kind: MutatingPolicy
metadata:
  name: mutate-namespaces
spec:
  matchConstraints: %s
  mutations:
  - patchType: ApplyConfiguration
    applyConfiguration:
      expression: '%s'
  %s
`, test.constraints, test.expression, test.extra)), &doc))

			engine := kyvernopolicy.NewEngine(
				nil, nil, kyvernopolicy.WithUnappliedPolicies([]map[string]any{doc}),
			)

			admitted, err := engine.AdmitNamespaces(
				t.Context(), []map[string]any{namespace("apps", nil)}, nil, nil, nil,
			)
			require.NoError(t, err)
			assert.Equal(t, test.known, len(admitted) == 1)
		})
	}
}

// A quoted literal stands for itself, so it reads nothing whatever it says.
func TestLiteralInAVariableIsNotARequestRead(t *testing.T) {
	t.Parallel()

	for expression, team := range map[string]string{
		`{{ 'request.name' }}`:                              "request.name",
		"{{ `\"request.name\"` }}":                          "request.name",
		`{{ request.name }}`:                                "",
		`{{ join('request.name', [request.name]) }}`:        "",
		`{{ request."name" }}`:                              "",
		`{{ join('it\'s', [request.name, 'x']) }}`:          "",
		`{{ to_string('{{ request.name }}') }}`:             "",
		`{{ lookup(request, 'name') }}`:                     "",
		`{{ join('-', ['request.name', 'request.kind']) }}`: "request.name-request.kind",
	} {
		t.Run(expression, func(t *testing.T) {
			t.Parallel()

			value, err := yaml.Marshal(expression)
			require.NoError(t, err)

			engine := kyvernopolicy.NewEngine([]kyvernov1.PolicyInterface{policy(t, sprintf(`
apiVersion: kyverno.io/v1
kind: ClusterPolicy
metadata:
  name: set-team
spec:
  rules:
  - name: set-team
    match:
      any:
      - resources:
          kinds: [ConfigMap]
    mutate:
      patchStrategicMerge:
        metadata:
          labels:
            team: %s
`, value))}, nil)

			admitted, violations, err := engine.EvaluateAdmission(
				t.Context(), configMap("default", nil), nil,
			)
			require.NoError(t, err)

			if team == "" {
				require.Len(t, violations, 1)
				assert.True(t, violations[0].Unsupported)
				assert.Empty(t, labelsOf(t, admitted))

				return
			}

			assert.Empty(t, violations)
			assert.Equal(t, map[string]string{"team": team}, labelsOf(t, admitted))
		})
	}
}
