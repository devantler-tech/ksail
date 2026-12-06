package workload

import (
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/svc/ephemeral"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func TestObservedKyvernoValidatesLabelsAsCollected(t *testing.T) {
	t.Parallel()

	policy := decodeDocuments([]byte(`apiVersion: kyverno.io/v1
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
`))
	require.Len(t, policy, 1)

	plan := &ephemeral.Plan{
		Resources: []*unstructured.Unstructured{{Object: policy[0]}},
	}
	observed := []byte(`apiVersion: v1
kind: ConfigMap
metadata:
  name: observed-child
  namespace: default
`)

	err := evaluateObservedKyverno(t.Context(), plan, observed, nil, &celViolationSink{})
	require.ErrorIs(t, err, ErrKyvernoPolicyViolation)
	require.ErrorContains(
		t, err, `rule "check-team" failed for ConfigMap/default/observed-child`,
	)
}
