package kyvernopolicy_test

import (
	"encoding/json"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/svc/gitops/kyvernopolicy"
	kyvernov1 "github.com/kyverno/kyverno/api/kyverno/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const requesterMutation = `
apiVersion: kyverno.io/v1
kind: ClusterPolicy
metadata:
  name: requester
spec:
  rules:
  - name: add-team
    match:
      any:
      - resources:
          kinds: [ConfigMap]
        %s
    exclude:
      any:
      - resources:
          kinds: [Secret]
        %s
    mutate:
      patchStrategicMerge:
        metadata:
          labels:
            team: "%s"
`

func TestMutationDependingOnUnknownRequesterIsNamed(t *testing.T) {
	t.Parallel()

	const adminRole = "clusterRoles: [cluster-admin]"

	bob := "subjects: [{kind: User, name: bob}]"
	known := &kyvernopolicy.Identity{Username: "bob", Groups: []string{"system:authenticated"}}

	cases := map[string]struct {
		match, exclude, value string
		identity              *kyvernopolicy.Identity
		applied               string
	}{
		"user name without identity": {value: "{{ request.userInfo.username }}"},
		"user name with default":     {value: "{{ request.userInfo.username || 'x' }}"},
		"service account":            {value: "{{ serviceAccountName }}"},
		"user name with identity": {
			value:    "{{ request.userInfo.username }}",
			identity: known,
			applied:  "bob",
		},
		"roles with identity": {
			value:    "{{ request.clusterRoles[0] || 'x' }}",
			identity: known,
		},
		"match role with identity":    {match: adminRole, value: "a", identity: known},
		"exclude role with identity":  {exclude: adminRole, value: "a", identity: known},
		"match subject":               {match: bob, value: "a"},
		"match subject with identity": {match: bob, value: "a", identity: known, applied: "a"},
		"object field of similar name": {
			value:   "{{ request.object.serviceAccountName || 'a' }}",
			applied: "a",
		},
	}

	for name, testCase := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			engine := kyvernopolicy.NewEngine([]kyvernov1.PolicyInterface{policy(t, sprintf(
				requesterMutation, testCase.match, testCase.exclude, testCase.value,
			))}, nil)
			mutated, violations, err := engine.EvaluateAdmission(
				t.Context(), configMap("default", nil), testCase.identity,
			)
			require.NoError(t, err)

			if testCase.applied != "" {
				assert.Empty(t, violations)
				assert.Equal(t, map[string]string{"team": testCase.applied}, labelsOf(t, mutated))

				return
			}

			requireOneUnsupported(t, violations, "add-team", "unknown offline")
			assert.Empty(t, labelsOf(t, mutated))
		})
	}
}

func TestMutationWithMissingAPICallFixtureDoesNotBlock(t *testing.T) {
	t.Parallel()

	engine := kyvernopolicy.NewEngine(
		[]kyvernov1.PolicyInterface{policy(t, sprintf(
			contextMutation, "apiCall: {urlPath: /api/v1/namespaces/default/configmaps/teams}", "",
		))},
		nil,
		kyvernopolicy.WithAPICallResponses(kyvernopolicy.APICallResponses{
			{Method: "GET", URLPath: "/api/v1/namespaces"}: json.RawMessage(`{}`),
		}),
	)

	mutated, violations, err := engine.EvaluateAdmission(
		t.Context(), configMap("default", nil), nil,
	)
	require.NoError(t, err)
	require.Len(t, violations, 1)
	assert.True(t, violations[0].Error)
	assert.False(t, violations[0].Blocking)
	assert.Contains(t, violations[0].Message, "mutations are applied")
	assert.Empty(t, labelsOf(t, mutated))
}

const dependentMutation = `
apiVersion: kyverno.io/v1
kind: ClusterPolicy
metadata:
  name: dependent
spec:
  %s
  rules:
  - name: first
    match:
      any:
      - resources:
          kinds: [ConfigMap]
          %s
    context:
    - name: src
      configMap: {name: teams, namespace: default}
    mutate:
      patchStrategicMerge:
        metadata:
          labels:
            first: "{{ src.data.team }}"
  - name: second
    match:
      any:
      - resources:
          kinds: [ConfigMap]
    mutate:
      patchStrategicMerge:
        metadata:
          labels:
            second: "%s"
`

func TestFailedMutationDoesNotBlockOrStopOtherPolicies(t *testing.T) {
	t.Parallel()

	engine := kyvernopolicy.NewEngine([]kyvernov1.PolicyInterface{
		policy(t, sprintf(dependentMutation, "", "", "{{ request.object.metadata.labels.first }}")),
		policy(t, namespacedTeamMutation),
	}, nil)

	mutated, violations, err := engine.EvaluateAdmission(
		t.Context(), configMap("default", nil), nil,
	)
	require.NoError(t, err)
	require.Len(t, violations, 2)

	for index, rule := range []string{"first", "second"} {
		assert.Equal(t, rule, violations[index].Rule)
		assert.False(t, violations[index].Blocking)
	}

	assert.Equal(t, map[string]string{"team": "platform"}, labelsOf(t, mutated))
}

const namespacedTeamMutation = `
apiVersion: kyverno.io/v1
kind: Policy
metadata:
  name: add-team
  namespace: default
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

func TestKnownNamespaceLabelsDecideWhetherAMutationMatches(t *testing.T) {
	t.Parallel()

	engine := kyvernopolicy.NewEngine(
		[]kyvernov1.PolicyInterface{policy(t, sprintf(
			dependentMutation, "applyRules: One",
			"namespaceSelector: {matchLabels: {env: prod}}", "applied",
		))},
		[]map[string]any{namespace("default", map[string]any{"env": "dev"})},
	)

	mutated, violations, err := engine.EvaluateAdmission(
		t.Context(), configMap("default", nil), nil,
	)
	require.NoError(t, err)
	assert.Empty(t, violations)
	assert.Equal(t, map[string]string{"second": "applied"}, labelsOf(t, mutated))
}

func TestOmittedMutateDigestIsNamed(t *testing.T) {
	t.Parallel()

	_, violations, err := kyvernopolicy.NewEngine([]kyvernov1.PolicyInterface{policy(t, `
apiVersion: kyverno.io/v1
kind: ClusterPolicy
metadata:
  name: pin-images
spec:
  rules:
  - name: pin
    match:
      any:
      - resources:
          kinds: [ConfigMap]
    verifyImages:
    - imageReferences: ["ghcr.io/example/*"]
`)}, nil).EvaluateAdmission(t.Context(), configMap("default", nil), nil)
	require.NoError(t, err)
	requireOneUnsupported(t, violations, "pin", "image registry")
}

func TestImageValidatingPolicyIsNamedUnlessItKeepsTags(t *testing.T) {
	t.Parallel()

	doc := map[string]any{
		"apiVersion": "policies.kyverno.io/v1",
		"kind":       "ImageValidatingPolicy",
		"metadata":   map[string]any{"name": "verify"},
	}

	_, found := kyvernopolicy.UnsupportedMutatingPolicy(doc)
	assert.True(t, found)

	doc["spec"] = map[string]any{
		"validationConfigurations": map[string]any{"mutateDigest": false},
	}

	_, found = kyvernopolicy.UnsupportedMutatingPolicy(doc)
	assert.False(t, found)
}
