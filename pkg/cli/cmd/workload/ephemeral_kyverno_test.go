package workload_test

import (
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

	_, err := workload.ExportEvaluateObservedKyverno(t.Context(), plan, observed)
	require.ErrorIs(t, err, workload.ErrKyvernoPolicyViolation)
	require.ErrorContains(
		t, err, `rule "check-team" failed for ConfigMap/default/observed-child`,
	)
}

const namespaceAnnotationMutation = `apiVersion: kyverno.io/v1
kind: ClusterPolicy
metadata:
  name: annotate-namespaces
spec:
  rules:
    - name: add-owner
      match:
        any:
          - resources:
              kinds: [Namespace]
      mutate:
        patchStrategicMerge:
          metadata:
            annotations:
              owner: platform
`

// The disposable cluster creates Namespaces before the policies are active, so only
// labels that no mutation touches are known.
func TestObservedKyvernoSelectsOnDeclaredNamespaceLabels(t *testing.T) {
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

			_, err := evaluateObserved(t, observed, required, inProd)
			require.ErrorContains(t, err, name)

			_, err = evaluateObserved(t, observed, required, namespaceLabelMutation, inProd)
			require.ErrorContains(t, err, name)

			_, err = evaluateObserved(
				t, observed, required, namespaceAnnotationMutation, inProd,
			)
			require.ErrorContains(t, err, name)

			warnings, err := evaluateObserved(
				t, observed, required, namespaceLabelMutation, namespace,
			)
			require.NoError(t, err)
			assert.Contains(t, warnings, name)
			assert.Contains(t, warnings, "namespaceSelector cannot be evaluated offline")

			warnings, err = evaluateObserved(
				t, observed, required, namespaceLabelFromConfigMap, namespace,
			)
			require.NoError(t, err)
			assert.Contains(t, warnings, "namespaceSelector cannot be evaluated offline")
			assert.Contains(
				t, warnings,
				`policy "label-namespaces-from-configmap" rule "add-env" not evaluable offline`,
			)
		})
	}
}

func evaluateObserved(t *testing.T, observed []byte, contents ...string) (string, error) {
	t.Helper()

	plan := &ephemeral.Plan{}

	for _, content := range contents {
		var doc map[string]any

		require.NoError(t, yaml.Unmarshal([]byte(content), &doc))
		plan.Resources = append(plan.Resources, &unstructured.Unstructured{Object: doc})
	}

	//nolint:wrapcheck // The test asserts on the production error itself.
	return workload.ExportEvaluateObservedKyverno(t.Context(), plan, observed)
}
