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

type labelWriteCase struct {
	mutation string
	known    bool
}

//nolint:funlen // A table of cases.
func labelWriteCases() map[string]labelWriteCase {
	return map[string]labelWriteCase{
		"annotation": {
			`patchStrategicMerge: {metadata: {annotations: {owner: "{{ src.data.owner }}"}}}`, true,
		},
		"label": {
			`patchStrategicMerge: {metadata: {labels: {owner: "{{ src.data.owner }}"}}}`, false,
		},
		"annotation about labels": {
			`patchStrategicMerge: {metadata: {annotations: {labels: "{{ src.data.labels }}"}}}`,
			true,
		},
		"label if absent": {
			`patchStrategicMerge: {metadata: {+(labels): {owner: "{{ src.data.owner }}"}}}`, false,
		},
		"patch of an escaped label": {
			`patchesJson6902: '[{"op":"remove","path":"/metadata/labe\u006cs/env"}]'`, false,
		},
		"move of a label": {
			`patchesJson6902: '[{"op":"move","from":"/metadata/labels/env","path":"/metadata/annotations/env"}]'`,
			false,
		},
		"patch of an annotation about labels": {
			`patchesJson6902: '[{"op":"add","path":"/metadata/annotations/labels","value":"x"}]'`,
			true,
		},
		"patch of an annotation named by a variable": {
			`patchesJson6902: '[{"op":"add","path":"/metadata/annotations/{{ src.data.key }}","value":"x"}]'`,
			true,
		},
		"patch of a metadata field named by a variable": {
			`patchesJson6902: '[{"op":"add","path":"/metadata/{{ src.data.key }}","value":"x"}]'`,
			false,
		},
		"field named by a variable": {
			`patchStrategicMerge: {metadata: {"{{ src.data.field }}": {owner: me}}}`, false,
		},
		"metadata from a variable": {
			`patchStrategicMerge: {metadata: "{{ src.data.metadata }}"}`, false,
		},
		"replaced metadata": {
			`patchStrategicMerge: {metadata: {$patch: replace, name: "{{ src.data.name }}"}}`,
			false,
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
	}
}

// A mutation that cannot be evaluated makes the labels unknown only when it may write
// them. Otherwise a rule that selects on a declared label must still be enforced.
func TestUnevaluatedMutationKeepsLabelsItCannotWrite(t *testing.T) {
	t.Parallel()

	for name, test := range labelWriteCases() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			engine := kyvernopolicy.NewEngine([]kyvernov1.PolicyInterface{
				policy(t, sprintf(namespaceMutationFromConfigMap, test.mutation)),
			}, nil)

			assertLabelsKnown(t, engine, test.known)
		})
	}
}

// A background mutation can also change the Namespace that starts it.
func TestBackgroundMutationOfNamespacesMakesLabelsUnknown(t *testing.T) {
	t.Parallel()

	for target, known := range map[string]bool{
		`{apiVersion: v1, kind: Namespace, name: "{{ request.object.metadata.name }}"}`: false,
		`{apiVersion: v1, kind: "*", name: apps}`:                                       false,
		`{apiVersion: v1, kind: ConfigMap, name: other, namespace: apps}`:               true,
	} {
		for patch, writesLabels := range map[string]bool{
			`{metadata: {labels: {env: test}}}`:       true,
			`{metadata: {annotations: {touched: x}}}`: false,
		} {
			t.Run(target+patch, func(t *testing.T) {
				t.Parallel()

				engine := kyvernopolicy.NewEngine([]kyvernov1.PolicyInterface{
					policy(t, sprintf(`
apiVersion: kyverno.io/v1
kind: ClusterPolicy
metadata: {name: background}
spec:
  rules:
  - name: from-configmap
    match: {any: [{resources: {kinds: [Namespace]}}]}
    mutate: {targets: [%s], patchStrategicMerge: %s}
`, target, patch)),
				}, nil)

				assertLabelsKnown(t, engine, known || !writesLabels)
			})
		}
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
//
//nolint:funlen // Table-driven test coverage is naturally long.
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
		"labels":            {constraints: sprintf(constraints, "namespaces", ""), expression: labels},
		"every resource":    {constraints: sprintf(constraints, `"*"`, ""), expression: labels},
		"this Namespace":    {constraints: sprintf(constraints, "namespaces", ", resourceNames: [apps]"), expression: labels},
		"every subresource": {constraints: sprintf(constraints, `"namespaces/*"`, ""), expression: labels},
		"namespaced scope": {
			constraints: sprintf(constraints, `"*"`, ", scope: Namespaced"),
			expression:  labels, known: true,
		},
		"cluster scope": {
			constraints: sprintf(constraints, `"*"`, ", scope: Cluster"), expression: labels,
		},
		"excluded in namespaced scope": {
			constraints: `{resourceRules: [{apiGroups: [""], apiVersions: [v1], operations: [CREATE], ` +
				`resources: [namespaces]}], excludeResourceRules: [{apiGroups: [""], ` +
				`apiVersions: [v1], operations: [CREATE], resources: ["*"], scope: Namespaced}]}`,
			expression: labels,
		},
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

// The labels of a Namespace stay known only when a MutatingPolicy's expressions show that
// it leaves them alone.
func TestMutatingPolicyExpressionDecidesWhetherLabelsAreKnown(t *testing.T) {
	t.Parallel()

	for expression, known := range map[string]bool{
		`[JSONPatch{op: "add", path: "/metadata/annotations/a", value: "b"}]`:                               true,
		`[JSONPatch{op: "add", path: '/metadata/annotations/labels', value: "labels: x"}]`:                  true,
		`[JSONPatch{op: "add", path: "/metadata/annotations/a", value: object.metadata.labels.env}]`:        true,
		`[JSONPatch{op: "remove", path: "/metadata/labels/env"}]`:                                           false,
		`[JSONPatch{op: "remove", path: "/metadata/la" + "bels/env"}]`:                                      false,
		`[JSONPatch{op: "remove", path: "/metadata/la\u0062els/env"}]`:                                      false,
		`[JSONPatch{op: "remove", path: variables.path}]`:                                                   false,
		`[JSONPatch{op: "move", from: "/metadata/labels/env", path: "/metadata/annotations/env"}]`:          false,
		`[JSONPatch{op: "add", path: "/metadata/annotations/a", value: "b"}, JSONPatch{path: "/metadata"}]`: false,
		`[JSONPatch{op: "add", path: "/metadata/annotations/a", value: "from: x"}]`:                         true,
		`[JSONPatch{op: "add", path: "/metadata/annotations/" + variables.key, value: "x"}]`:                true,
		`[JSONPatch{op: "add", path: "/metadata/" + variables.key, value: "x"}]`:                            false,
		`[JSONPatch{op: "add", path: "/metadata/annotations/a", from: variables.path}]`:                     false,
		`[JSONPatch{op: "remove"}]`: false,
		"[JSONPatch{op: \"remove\", path // target\n : \"/metadata/labels/env\"}]":              false,
		`Object{metadata: Object.metadata{annotations: Object.metadata.annotations{a: "b"}}}`:   true,
		`Object{metadata: Object.metadata{labels: Object.metadata.labels{env: "prod"}}}`:        false,
		"Object{metadata: Object.metadata{labels // all\n : Object.metadata.labels{a: \"b\"}}}": false,
		`[.JSONPatch{op: "remove", path: "/metadata/labels/env"}]`:                              false,
		`.Object{metadata: variables.metadata}`:                                                 false,
		`Object{metadata: variables.metadata}`:                                                  false,
		`not an expression`:                                                                     false,
	} {
		t.Run(expression, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, known, labelsKnownAfter(t, "CREATE", expression))
		})
	}
}

// Offline validation simulates the creation of a Namespace, so a policy that only acts on
// updates does not take its labels away.
func TestMutatingPolicyForUpdatesKeepsLabelsKnown(t *testing.T) {
	t.Parallel()

	const removeLabel = `[JSONPatch{op: "remove", path: "/metadata/labels/env"}]`

	assert.True(t, labelsKnownAfter(t, "UPDATE", removeLabel))
	assert.False(t, labelsKnownAfter(t, "*", removeLabel))
}

func labelsKnownAfter(t *testing.T, operation, expression string) bool {
	t.Helper()

	doc := map[string]any{
		"apiVersion": "policies.kyverno.io/v1", "kind": "MutatingPolicy",
		"metadata": map[string]any{"name": "patch-namespaces"},
		"spec": map[string]any{
			"matchConstraints": map[string]any{"resourceRules": []any{map[string]any{
				"apiGroups": []any{""}, "apiVersions": []any{"v1"},
				"operations": []any{operation}, "resources": []any{"namespaces"},
			}}},
			"mutations": []any{map[string]any{
				"patchType": "JSONPatch",
				"jsonPatch": map[string]any{"expression": expression},
			}},
		},
	}

	admitted, err := kyvernopolicy.NewEngine(
		nil, nil, kyvernopolicy.WithUnappliedPolicies([]map[string]any{doc}),
	).AdmitNamespaces(
		t.Context(), []map[string]any{namespace("apps", nil)}, nil, nil, nil,
	)
	require.NoError(t, err)

	return len(admitted) == 1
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
