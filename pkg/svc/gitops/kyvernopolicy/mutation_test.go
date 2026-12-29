package kyvernopolicy_test

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/client/kustomize"
	"github.com/devantler-tech/ksail/v7/pkg/svc/gitops/kyvernopolicy"
	kyvernov1 "github.com/kyverno/kyverno/api/kyverno/v1"
	kyvernov2 "github.com/kyverno/kyverno/api/kyverno/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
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
            partial: applied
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
            fixture: "{{ invalidContext }}"
`

const mutationDependingOnPartialState = `
apiVersion: kyverno.io/v1
kind: Policy
metadata:
  name: derive-owner
  namespace: default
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

func TestRulesDependingOnAFailedMutationAreNamed(t *testing.T) {
	t.Parallel()

	for _, failure := range []kyvernov1.FailurePolicyType{kyvernov1.Ignore, kyvernov1.Fail} {
		for name, labels := range map[string]map[string]any{
			"without labels": nil,
			"with labels":    {"existing": "label"},
		} {
			t.Run(string(failure)+" "+name, func(t *testing.T) {
				t.Parallel()

				deriveOwner := policy(t, mutationDependingOnPartialState)
				deriveOwner.GetSpec().FailurePolicy = &failure
				engine := kyvernopolicy.NewEngine([]kyvernov1.PolicyInterface{
					policy(
						t,
						ignoredPartialMutation,
					),
					deriveOwner,
					policy(t, namespacedTeamMutation),
				}, nil)

				source := configMap("default", labels)
				mutated, violations, err := engine.EvaluateAdmission(t.Context(), source, nil)
				require.NoError(t, err)

				require.Len(t, violations, 2)
				assert.Equal(t, "error-in-context", violations[0].Rule)
				assert.True(t, violations[0].Error)
				assert.Equal(t, "add-owner", violations[1].Rule)
				assert.True(t, violations[1].Unsupported)

				// The rule that writes a fixed value on every ConfigMap still applies.
				want := map[string]string{"team": "platform"}

				assert.NotContains(t, labelsOf(t, mutated), "partial")

				if labels != nil {
					want["existing"] = "label"
				}

				assert.Equal(t, want, labelsOf(t, mutated))
			})
		}
	}
}

const clusterTeamMutation = `
apiVersion: kyverno.io/v1
kind: ClusterPolicy
metadata:
  name: add-team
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
`

func TestMutationAppliesClusterPoliciesBeforeNamespacePolicies(t *testing.T) {
	t.Parallel()

	// Shared ClusterPolicies are appended after the source's own policies.
	engine := kyvernopolicy.NewEngine(
		[]kyvernov1.PolicyInterface{
			policy(t, mutationDependingOnPartialState),
			policy(t, clusterTeamMutation),
		},
		nil,
	)
	source := configMap("default", nil)
	mutated, violations, err := engine.EvaluateAdmission(t.Context(), source, nil)
	require.NoError(t, err)
	require.Empty(t, violations)

	labels, _, err := unstructured.NestedStringMap(mutated, "metadata", "labels")
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"team": "platform", "owner": "platform"}, labels)
}

func TestMutationReinvokesEarlierWebhookAfterLaterChange(t *testing.T) {
	t.Parallel()

	deriveOwner := policy(t, mutationDependingOnPartialState)
	ignore := kyvernov1.Ignore
	deriveOwner.GetSpec().FailurePolicy = &ignore

	acknowledgeOwner := policy(t, `
apiVersion: kyverno.io/v1
kind: Policy
metadata:
  name: acknowledge-owner
  namespace: default
spec:
  rules:
  - name: acknowledge-owner
    match:
      any:
      - resources:
          kinds: [ConfigMap]
          selector:
            matchLabels:
              owner: platform
    mutate:
      patchStrategicMerge:
        metadata:
          labels:
            acknowledged: "true"
`)
	engine := kyvernopolicy.NewEngine(
		[]kyvernov1.PolicyInterface{deriveOwner, policy(t, clusterTeamMutation), acknowledgeOwner},
		nil,
	)
	mutated, violations, err := engine.EvaluateAdmission(
		t.Context(), configMap("default", nil), nil,
	)
	require.NoError(t, err)
	require.Empty(t, violations)

	// Fail adds team, making the earlier Ignore webhook eligible to add owner.
	// Fail stays out of the follow-up pass because nothing changed after Fail.
	labels, _, err := unstructured.NestedStringMap(mutated, "metadata", "labels")
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"team": "platform", "owner": "platform"}, labels)
}

const appendConfigMapFinalizer = `
apiVersion: kyverno.io/v1
kind: ClusterPolicy
metadata:
  name: add-finalizer
spec:
  failurePolicy: Ignore
  rules:
  - name: add-finalizer
    match:
      any:
      - resources:
          kinds: [ConfigMap]
    mutate:
      patchesJson6902: |
        - op: add
          path: /metadata/finalizers/-
          value: example.invalid/added
`

func TestMutationDoesNotReinvokeEarlierWebhookForExemption(t *testing.T) {
	t.Parallel()

	exception, err := kyvernopolicy.DecodeClassicPolicyException(decodeYAML(t, `
apiVersion: kyverno.io/v2
kind: PolicyException
metadata:
  name: skip-team
  namespace: kyverno
spec:
  exceptions:
  - policyName: add-team
    ruleNames: [add-team]
  match:
    any:
    - resources:
        kinds: [ConfigMap]
`))
	require.NoError(t, err)

	engine := kyvernopolicy.NewEngine(
		[]kyvernov1.PolicyInterface{
			policy(t, appendConfigMapFinalizer),
			policy(t, clusterTeamMutation),
		},
		nil,
		kyvernopolicy.WithClassicPolicyExceptions([]*kyvernov2.PolicyException{exception}),
	)
	source := configMap("default", nil)
	require.NoError(t, unstructured.SetNestedStringSlice(
		source, []string{"example.invalid/original"}, "metadata", "finalizers",
	))

	mutated, violations, err := engine.EvaluateAdmission(t.Context(), source, nil)
	require.NoError(t, err)
	require.Len(t, violations, 1)
	assert.Equal(t, "kyverno/skip-team", violations[0].ExemptedBy)

	finalizers, _, err := unstructured.NestedStringSlice(mutated, "metadata", "finalizers")
	require.NoError(t, err)
	assert.Equal(t, []string{"example.invalid/original", "example.invalid/added"}, finalizers)
}

const replaceAdmissionImage = `
apiVersion: kyverno.io/v1
kind: ClusterPolicy
metadata:
  name: replace-image
spec:
  rules:
  - name: replace-image
    match:
      any:
      - resources:
          kinds: [Pod]
    mutate:
      patchStrategicMerge:
        spec:
          containers:
          - (name): app
            image: redis:7
`

const annotateAdmissionImage = `
apiVersion: kyverno.io/v1
kind: Policy
metadata:
  name: annotate-image
  namespace: default
spec:
  rules:
  - name: annotate-image
    match:
      any:
      - resources:
          kinds: [Pod]
    mutate:
      patchStrategicMerge:
        metadata:
          annotations:
            request-image: "{{ request.object.spec.containers[0].image }}"
            original-image-name: "{{ images.containers.app.name }}"
`

func TestMutationKeepsOriginalImageContextWithinEachWebhook(t *testing.T) {
	t.Parallel()

	for _, scenario := range []struct {
		name             string
		replaceFailure   kyvernov1.FailurePolicyType
		annotateFailure  kyvernov1.FailurePolicyType
		dedicatedWebhook bool
		wantOriginal     string
	}{
		{"shared webhook", kyvernov1.Fail, kyvernov1.Fail, false, "nginx"},
		{"different failure policies", kyvernov1.Ignore, kyvernov1.Fail, false, "redis"},
		{"dedicated webhook", kyvernov1.Fail, kyvernov1.Fail, true, "redis"},
		{"reinvoked webhook", kyvernov1.Fail, kyvernov1.Ignore, false, "redis"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			t.Parallel()

			replaceImage := policy(t, replaceAdmissionImage)
			replaceImage.GetSpec().FailurePolicy = &scenario.replaceFailure

			annotateImage := policy(t, annotateAdmissionImage)
			annotateImage.GetSpec().FailurePolicy = &scenario.annotateFailure

			if scenario.dedicatedWebhook {
				annotateImage.GetSpec().WebhookConfiguration = &kyvernov1.WebhookConfiguration{
					MatchConditions: []admissionregistrationv1.MatchCondition{
						{Name: "always", Expression: "true"},
					},
				}
			}

			engine := kyvernopolicy.NewEngine(
				[]kyvernov1.PolicyInterface{replaceImage, annotateImage},
				nil,
			)
			source := decodeYAML(t, `
apiVersion: v1
kind: Pod
metadata:
  namespace: default
  name: app
spec:
  containers:
  - name: app
    image: nginx:latest
`)
			mutated, violations, err := engine.EvaluateAdmission(t.Context(), source, nil)
			require.NoError(t, err)
			require.Empty(t, violations)

			annotations, _, err := unstructured.NestedStringMap(mutated, "metadata", "annotations")
			require.NoError(t, err)
			assert.Equal(t, "redis:7", annotations["request-image"])
			assert.Equal(t, scenario.wantOriginal, annotations["original-image-name"])
		})
	}
}

// A kustomize build replaces the schema that a mutation's merge patch reads. validate
// renders some folders while it evaluates others, so both must be safe at once. The race
// detector reports it when they are not.
func TestMutationIsSafeDuringKustomizeBuilds(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "kustomization.yaml"), []byte(
		"apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\n"+
			"configMapGenerator:\n- name: settings\n  literals: [a=b]\n"), 0o600))

	addTeam := policy(t, sprintf(requesterMutation, "", "", "a"))

	var group errgroup.Group

	for range 4 {
		group.Go(func() error {
			for range 20 {
				_, err := kustomize.NewClient().Build(t.Context(), dir)
				if err != nil {
					return fmt.Errorf("build: %w", err)
				}
			}

			return nil
		})
		group.Go(func() error {
			engine := kyvernopolicy.NewEngine([]kyvernov1.PolicyInterface{addTeam}, nil)

			for range 20 {
				_, _, err := engine.EvaluateAdmission(t.Context(), configMap("default", nil), nil)
				if err != nil {
					return fmt.Errorf("evaluate: %w", err)
				}
			}

			return nil
		})
	}

	require.NoError(t, group.Wait())
}
