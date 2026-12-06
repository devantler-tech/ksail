package kyvernopolicy_test

import (
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/svc/gitops/kyvernopolicy"
	kyvernov1 "github.com/kyverno/kyverno/api/kyverno/v1"
	"github.com/kyverno/kyverno/pkg/toggle"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const cascadeWithUnknownNamespace = `
apiVersion: kyverno.io/v1
kind: ClusterPolicy
metadata:
  name: cascaded-mutation
spec:
  rules:
  - name: add-stage
    match:
      any:
      - resources:
          kinds: [ConfigMap]
    mutate:
      patchStrategicMerge:
        metadata:
          labels:
            stage: ready
  - name: add-team
    match:
      any:
      - resources:
          kinds: [ConfigMap]
          selector:
            matchLabels:
              stage: ready
    mutate:
      patchStrategicMerge:
        metadata:
          labels:
            team: platform
  - name: namespace-owner
    match:
      any:
      - resources:
          kinds: [ConfigMap]
          namespaceSelector:
            matchLabels:
              env: production
    mutate:
      patchStrategicMerge:
        metadata:
          labels:
            owner: platform
`

func TestMutationCascadesWhenNamespaceLabelsAreUnknown(t *testing.T) {
	t.Parallel()

	engine := kyvernopolicy.NewEngine(
		[]kyvernov1.PolicyInterface{policy(t, cascadeWithUnknownNamespace)},
		nil,
	)
	mutated, violations, err := engine.EvaluateAdmission(
		t.Context(),
		configMap("unrendered", nil),
		nil,
	)
	require.NoError(t, err)

	labels, _, err := unstructured.NestedStringMap(mutated, "metadata", "labels")
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"stage": "ready", "team": "platform"}, labels)
	require.Len(t, violations, 1)
	assert.Equal(t, "namespace-owner", violations[0].Rule)
	assert.True(t, violations[0].Unsupported)
}

const ignoredPartialMutation = `
apiVersion: kyverno.io/v1
kind: ClusterPolicy
metadata:
  name: add-partial
spec:
  failurePolicy: Ignore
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
  - name: error-in-context
    match:
      any:
      - resources:
          kinds: [ConfigMap]
    context:
    - name: invalidContext
      variable:
        jmesPath: "request.object["
    mutate:
      patchStrategicMerge:
        metadata:
          annotations:
            fixture: unreachable
`

const mutationDependingOnPartialState = `
apiVersion: kyverno.io/v1
kind: ClusterPolicy
metadata:
  name: derive-owner
spec:
  rules:
  - name: add-owner
    match:
      any:
      - resources:
          kinds: [ConfigMap]
          selector:
            matchLabels:
              team: platform
    mutate:
      patchStrategicMerge:
        metadata:
          labels:
            owner: platform
`

type eagerKyvernoContext struct{ toggle.Toggles }

func (eagerKyvernoContext) EnableDeferredLoading() bool { return false }

func TestIgnoredMutationStillFeedsTheNextPolicyWithoutAdmittingItsPatch(t *testing.T) {
	t.Parallel()

	engine := kyvernopolicy.NewEngine(
		[]kyvernov1.PolicyInterface{
			policy(t, ignoredPartialMutation),
			policy(t, mutationDependingOnPartialState),
		},
		nil,
	)
	source := configMap("default", map[string]any{"existing": "label"})
	ctx := toggle.NewContext(t.Context(), eagerKyvernoContext{toggle.FromContext(t.Context())})
	mutated, violations, err := engine.EvaluateAdmission(ctx, source, nil)
	require.NoError(t, err)

	require.Len(t, violations, 1)
	assert.Equal(t, "error-in-context", violations[0].Rule)
	assert.True(t, violations[0].Error)
	assert.False(t, violations[0].Blocking)

	labels, _, err := unstructured.NestedStringMap(mutated, "metadata", "labels")
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"existing": "label", "owner": "platform"}, labels)
}
