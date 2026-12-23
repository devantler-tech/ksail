package workload_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/cli/cmd/workload"
	"github.com/devantler-tech/ksail/v7/pkg/svc/ephemeral"
	"github.com/devantler-tech/ksail/v7/pkg/svc/gitops/kyvernopolicy"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"
)

func TestObservedKyvernoValidatesLabelsAsCollected(t *testing.T) {
	t.Parallel()

	var policy map[string]any

	require.NoError(t, yaml.Unmarshal([]byte(`apiVersion: kyverno.io/v1
kind: ClusterPolicy
metadata:
  name: child-team-label
spec:
  rules:
    - name: add-team
      match:
        any:
          - resources:
              kinds: [ConfigMap]
      mutate:
        patchStrategicMerge:
          metadata:
            labels:
              team: platform
    - name: check-team
      match:
        any:
          - resources:
              kinds: [ConfigMap]
      validate:
        failureAction: Enforce
        message: Observed children must carry a team label
        pattern:
          metadata:
            labels:
              team: platform
`), &policy))

	plan := &ephemeral.Plan{
		Resources: []*unstructured.Unstructured{{Object: policy}},
	}
	observed := []byte(`apiVersion: v1
kind: ConfigMap
metadata:
  name: observed-child
  namespace: default
`)

	_, err := workload.ExportEvaluateObservedKyverno(t.Context(), plan, nil, observed, nil)
	require.ErrorIs(t, err, workload.ErrKyvernoPolicyViolation)
	require.ErrorContains(
		t, err, `rule "check-team" failed for ConfigMap/default/observed-child`,
	)
}

// The disposable cluster creates Namespaces before the policies are active, so the labels
// are the ones it has, whatever the source declares. A Namespace that a mutation would or
// may label differently is named.
func TestObservedKyvernoSelectsOnObservedNamespaceLabels(t *testing.T) {
	t.Parallel()

	observed := []byte(`apiVersion: v1
kind: ConfigMap
metadata:
  name: observed-child
  namespace: default
`)

	const (
		namespace = "apiVersion: v1\nkind: Namespace\nmetadata:\n  name: default\n"
		inProd    = namespace + "  labels: {env: prod}\n"
	)

	for name, required := range map[string]string{
		"require-team-in-prod":     teamRequiredInProd,
		"require-team-in-prod-cel": teamRequiredInProdCEL,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			const unmutated = `Namespace "default" was created before the policies were active`

			warnings, err := evaluateObserved(
				t, observed, inProd, required, namespaceLabelFromConfigMap, namespace,
			)
			require.ErrorContains(t, err, name)
			assert.Contains(t, warnings, unmutated)
			assert.Contains(t, warnings,
				`policy "label-namespaces-from-configmap" rule "add-env" not evaluable offline`)

			warnings, err = evaluateObserved(
				t, observed, namespace, required, namespaceLabelMutation, inProd,
			)
			require.NoError(t, err)
			assert.Contains(t, warnings, unmutated)

			warnings, err = evaluateObserved(
				t, observed, inProd, required, namespaceLabelMutation, namespace,
			)
			require.ErrorContains(t, err, name)
			assert.Empty(t, warnings)

			warnings, err = evaluateObserved(t, observed, "", required, inProd)
			require.NoError(t, err)
			assert.Contains(t, warnings, name)
			assert.Contains(t, warnings, "namespaceSelector cannot be evaluated offline")
		})
	}
}

// evaluateObserved checks the observed children in a cluster whose only Namespace is
// namespace, or that has none when it is empty, against the source in contents.
func evaluateObserved(
	t *testing.T, observed []byte, namespace string, contents ...string,
) (string, error) {
	t.Helper()

	return evaluateObservedWith(t, nil, observed, namespace, contents...)
}

// evaluateObservedWith is evaluateObserved with reviewed API responses.
func evaluateObservedWith(
	t *testing.T, responses kyvernopolicy.APICallResponses,
	observed []byte, namespace string, contents ...string,
) (string, error) {
	t.Helper()

	decode := func(content string) *unstructured.Unstructured {
		var doc map[string]any

		require.NoError(t, yaml.Unmarshal([]byte(content), &doc))

		return &unstructured.Unstructured{Object: doc}
	}

	plan := &ephemeral.Plan{}
	for _, content := range contents {
		plan.Resources = append(plan.Resources, decode(content))
	}

	var namespaces []*unstructured.Unstructured
	if namespace != "" {
		namespaces = append(namespaces, decode(namespace))
	}

	//nolint:wrapcheck // The test asserts on the production error itself.
	return workload.ExportEvaluateObservedKyverno(
		t.Context(), plan, namespaces, observed, responses,
	)
}

// The reviewed API responses that the offline checks use also decide whether a mutation
// would give an observed Namespace other labels.
func TestObservedKyvernoUsesReviewedAPIResponses(t *testing.T) {
	t.Parallel()

	const (
		namespace = "apiVersion: v1\nkind: Namespace\nmetadata:\n  name: apps\n  labels: {env: prod}\n"
		policy    = `apiVersion: kyverno.io/v1
kind: ClusterPolicy
metadata: {name: label-from-api}
spec:
  rules:
  - name: add-env
    match: {any: [{resources: {kinds: [Namespace]}}]}
    context:
    - name: env
      apiCall: {method: GET, urlPath: /api/v1/namespaces/source, jmesPath: metadata.labels.env}
    mutate:
      patchStrategicMerge: {metadata: {labels: {env: "{{ env }}"}}}
`
		unmutated = `Namespace "apps" was created before the policies were active`
	)

	child := []byte(
		`{"apiVersion":"v1","kind":"Secret","metadata":{"name":"child","namespace":"apps"}}`,
	)
	respond := func(env string) kyvernopolicy.APICallResponses {
		return kyvernopolicy.APICallResponses{
			{Method: "GET", URLPath: "/api/v1/namespaces/source"}: json.RawMessage(
				`{"metadata":{"labels":{"env":"` + env + `"}}}`,
			),
		}
	}

	warnings, err := evaluateObservedWith(t, respond("prod"), child, namespace, policy)
	require.NoError(t, err)
	assert.Empty(t, warnings)

	warnings, err = evaluateObservedWith(t, respond("test"), child, namespace, policy)
	require.NoError(t, err)
	assert.Contains(t, warnings, unmutated)
	assert.NotContains(t, warnings, "not evaluable offline")

	warnings, err = evaluateObserved(t, child, namespace, policy)
	require.NoError(t, err)
	assert.Contains(t, warnings, unmutated)
	assert.Contains(t, warnings, "not evaluable offline")
}

// A mutation that a child starts on another object is not evaluated, so it is named.
func TestObservedKyvernoNamesBackgroundMutation(t *testing.T) {
	t.Parallel()

	const policy = `apiVersion: kyverno.io/v1
kind: ClusterPolicy
metadata: {name: update-others}
spec:
  rules:
  - name: update-config
    match: {any: [{resources: {kinds: [Secret]}}]}
    mutate:
      targets: [{apiVersion: v1, kind: ConfigMap, name: other, namespace: apps}]
      patchStrategicMerge: {metadata: {annotations: {touched: "true"}}}
`

	for kind, named := range map[string]bool{"Secret": true, "Service": false} {
		child := []byte(`{"apiVersion":"v1","kind":"` + kind +
			`","metadata":{"name":"child","namespace":"apps"}}`)

		warnings, err := evaluateObserved(t, child, "", policy)
		require.NoError(t, err)
		assert.Equal(t, named, strings.Contains(
			warnings, `policy "update-others" rule "update-config" not evaluable offline`,
		), warnings)
	}
}

// Without policies nothing selects on Namespace labels, so they are not read.
func TestObservedKyvernoReadsNamespacesOnlyForPolicies(t *testing.T) {
	t.Parallel()

	require.NoError(t, workload.ExportEvaluateObservedWithoutNamespaces(t.Context()))
}
