package workload_test

import (
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/cli/cmd/workload"
	"github.com/devantler-tech/ksail/v7/pkg/svc/ephemeral"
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

	err := workload.ExportEvaluateObservedKyverno(t.Context(), plan, observed)
	require.ErrorIs(t, err, workload.ErrKyvernoPolicyViolation)
	require.ErrorContains(
		t, err, `rule "check-team" failed for ConfigMap/default/observed-child`,
	)
}

func TestObservedKyvernoSelectsOnMutatedNamespaceLabels(t *testing.T) {
	t.Parallel()

	observed := []byte(`apiVersion: v1
kind: ConfigMap
metadata:
  name: observed-child
  namespace: default
`)

	for name, required := range map[string]string{
		"require-team-in-prod":     teamRequiredInProd,
		"require-team-in-prod-cel": teamRequiredInProdCEL,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			plan := &ephemeral.Plan{}

			for _, content := range []string{
				required, namespaceLabelMutation,
				"apiVersion: v1\nkind: Namespace\nmetadata:\n  name: default\n",
			} {
				var doc map[string]any

				require.NoError(t, yaml.Unmarshal([]byte(content), &doc))
				plan.Resources = append(plan.Resources, &unstructured.Unstructured{Object: doc})
			}

			err := workload.ExportEvaluateObservedKyverno(t.Context(), plan, observed)
			require.ErrorContains(t, err, name)
		})
	}
}
