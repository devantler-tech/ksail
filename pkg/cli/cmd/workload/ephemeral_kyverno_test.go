package workload_test

import (
	"strings"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/cli/cmd/workload"
	"github.com/devantler-tech/ksail/v7/pkg/svc/ephemeral"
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

	_, err := workload.ExportEvaluateObservedKyverno(t.Context(), plan, nil, observed)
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
	return workload.ExportEvaluateObservedKyverno(t.Context(), plan, namespaces, observed)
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
