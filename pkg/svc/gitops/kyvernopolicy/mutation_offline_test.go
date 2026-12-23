package kyvernopolicy_test

import (
	"encoding/json"
	"maps"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/svc/gitops/kyvernopolicy"
	kyvernov1 "github.com/kyverno/kyverno/api/kyverno/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const contextMutation = `
apiVersion: kyverno.io/v1
kind: ClusterPolicy
metadata:
  name: team-from-context
spec:
  rules:
  - name: add-team
    match:
      any:
      - resources:
          kinds: [ConfigMap]
    context:
    - name: src
      %s
    mutate:
      patchStrategicMerge:
        metadata:
          labels:
            team: "{{ src.data.team%s }}"
`

const foreachContextMutation = `
apiVersion: kyverno.io/v1
kind: ClusterPolicy
metadata:
  name: team-from-context
spec:
  rules:
  - name: add-team
    match:
      any:
      - resources:
          kinds: [ConfigMap]
    mutate:
      foreach:
      - list: "['platform']"
        context:
        - name: src
          configMap: {name: teams, namespace: default}
        patchStrategicMerge:
          metadata:
            labels:
              team: "{{ src.data.team || element }}"
`

func labelsOf(t *testing.T, document map[string]any) map[string]string {
	t.Helper()

	labels, _, err := unstructured.NestedStringMap(document, "metadata", "labels")
	require.NoError(t, err)

	return labels
}

func requireOneUnsupported(
	t *testing.T, violations []kyvernopolicy.Violation, rule, message string,
) {
	t.Helper()

	require.Len(t, violations, 1)
	assert.Equal(t, rule, violations[0].Rule)
	assert.Contains(t, violations[0].Message, message)
	assert.True(t, violations[0].Unsupported)
	assert.False(t, violations[0].Blocking)
}

func TestMutationWithUnloadableContextIsNamedAndNotApplied(t *testing.T) {
	t.Parallel()

	sources := map[string]string{
		"configMap":       "configMap: {name: teams, namespace: default}",
		"apiCall":         "apiCall: {urlPath: /api/v1/namespaces/default/configmaps/teams}",
		"globalReference": "globalReference: {name: teams}",
		"imageRegistry":   "imageRegistry: {reference: ghcr.io/example/app}",
	}

	mutations := map[string]string{"foreach": foreachContextMutation}
	for name, source := range sources {
		mutations[name+" with default"] = sprintf(contextMutation, source, " || 'platform'")
		mutations[name+" without default"] = sprintf(contextMutation, source, "")
	}

	for name, mutation := range mutations {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			engine := kyvernopolicy.NewEngine(
				[]kyvernov1.PolicyInterface{policy(t, mutation)}, nil,
			)
			mutated, violations, err := engine.EvaluateAdmission(
				t.Context(), configMap("default", nil), nil,
			)
			require.NoError(t, err)
			requireOneUnsupported(t, violations, "add-team", `context entry "src"`)
			assert.Empty(t, labelsOf(t, mutated))
		})
	}
}

func TestMutationReadsAPICallFixture(t *testing.T) {
	t.Parallel()

	path := "/api/v1/namespaces/default/configmaps/teams"
	engine := kyvernopolicy.NewEngine(
		[]kyvernov1.PolicyInterface{policy(t, sprintf(
			contextMutation, "apiCall: {urlPath: "+path+"}", "",
		))},
		nil,
		kyvernopolicy.WithAPICallResponses(kyvernopolicy.APICallResponses{
			{Method: "GET", URLPath: path}: json.RawMessage(`{"data":{"team":"billing"}}`),
		}),
	)

	mutated, violations, err := engine.EvaluateAdmission(
		t.Context(), configMap("default", nil), nil,
	)
	require.NoError(t, err)
	assert.Empty(t, violations)
	assert.Equal(t, map[string]string{"team": "billing"}, labelsOf(t, mutated))
}

const conditionalMutation = `
apiVersion: kyverno.io/v1
kind: ClusterPolicy
metadata:
  name: conditional
spec:
  webhookConfiguration:
    matchConditions:
    - name: condition
      expression: "%s"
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

type conditionCase struct {
	expression string
	labels     map[string]string
	message    string
}

func conditionCases() map[string]conditionCase {
	return map[string]conditionCase{
		"true": {
			expression: "object.kind == 'ConfigMap'",
			labels:     map[string]string{"team": "platform"},
		},
		"false": {expression: "object.kind == 'Secret'"},
		// The API server sees no old object, so it never calls the webhook.
		"old object": {expression: "oldObject != null"},
		// The API server calls the webhook, but Kyverno sees an empty old object.
		"no old object": {expression: "oldObject == null"},
		"any old object": {
			expression: "oldObject == null || !has(oldObject.metadata)",
			labels:     map[string]string{"team": "platform"},
		},
		"error": {
			expression: "object.metadata.labels['missing'] == 'x'",
			message:    "matchConditions cannot be evaluated offline",
		},
		"request resource": {
			expression: "request.resource.resource != 'configmaps'",
			message:    "request data that is unknown offline",
		},
		"grouped request resource": {
			expression: "(request).resource.resource != 'configmaps'",
			message:    "request data that is unknown offline",
		},
		"optional request resource": {
			expression: "request.?resource.resource.orValue('') != 'configmaps'",
			message:    "request data that is unknown offline",
		},
		"aliased request": {
			expression: "[request].exists(r, r.resource.resource != 'configmaps')",
			message:    "request data that is unknown offline",
		},
		"grouped authorizer": {
			expression: "!(authorizer).group('').resource('x').check('get').allowed()",
			message:    "request data that is unknown offline",
		},
		"known request data": {
			expression: "(request).namespace == 'default' && request.operation == 'CREATE'",
			labels:     map[string]string{"team": "platform"},
		},
		"resource named in text": {
			expression: "object.metadata.name != 'request.resource'",
			labels:     map[string]string{"team": "platform"},
		},
		"defaulted requester": {
			expression: "request.userInfo.username != 'bob'",
			message:    "the requester, which is unknown offline",
		},
		"unknown requester": {
			expression: "!('system:nodes' in request.userInfo.groups)",
			message:    "matchConditions cannot be evaluated offline",
		},
	}
}

// namesakeCases use a local variable with the name of an admission input.
func namesakeCases() map[string]conditionCase {
	return map[string]conditionCase{
		"variable named like the request": {
			expression: "['a'].exists(request, request == 'a')",
			labels:     map[string]string{"team": "platform"},
		},
		"variable named like the authorizer": {
			expression: "['a'].all(authorizer, authorizer == 'a')",
			labels:     map[string]string{"team": "platform"},
		},
		"request in the range of its namesake": {
			expression: "[request].exists(request, request.resource.resource != 'configmaps')",
			message:    "request data that is unknown offline",
		},
		"root request beside its namesake": {
			expression: "['a'].exists(request, .request.resource.resource != request)",
			message:    "request data that is unknown offline",
		},
	}
}

func TestMutationMatchConditions(t *testing.T) {
	t.Parallel()

	cases := conditionCases()
	maps.Copy(cases, namesakeCases())

	for name, testCase := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			engine := kyvernopolicy.NewEngine([]kyvernov1.PolicyInterface{
				policy(t, sprintf(conditionalMutation, testCase.expression)),
			}, nil)
			mutated, violations, err := engine.EvaluateAdmission(
				t.Context(), configMap("default", nil), nil,
			)
			require.NoError(t, err)
			assert.Equal(t, testCase.labels, labelsOf(t, mutated))

			if testCase.message == "" {
				assert.Empty(t, violations)

				return
			}

			requireOneUnsupported(t, violations, "add-team", testCase.message)
		})
	}
}

const cascadeBehindUnknownCondition = `
apiVersion: kyverno.io/v1
kind: ClusterPolicy
metadata:
  name: cascade
spec:
  applyRules: %s
  webhookConfiguration:
    matchConditions:
    - name: resource
      expression: "request.resource.resource == 'configmaps'"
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
  - name: on-stage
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
`

// A rule that an earlier rule of the same policy could make match is named as well.
func TestUnknownMatchConditionNamesCascadingRules(t *testing.T) {
	t.Parallel()

	for applyRules, expected := range map[string][]string{
		"All": {"add-stage", "on-stage"},
		"One": {"add-stage"},
	} {
		t.Run(applyRules, func(t *testing.T) {
			t.Parallel()

			engine := kyvernopolicy.NewEngine([]kyvernov1.PolicyInterface{
				policy(t, sprintf(cascadeBehindUnknownCondition, applyRules)),
			}, nil)
			_, violations, err := engine.EvaluateAdmission(
				t.Context(), configMap("default", nil), nil,
			)
			require.NoError(t, err)

			named := make([]string, 0, len(violations))
			for _, violation := range violations {
				named = append(named, violation.Rule)
			}

			assert.Equal(t, expected, named)
		})
	}
}

const existingAfterLabel = `
apiVersion: kyverno.io/v1
kind: ClusterPolicy
metadata:
  name: update-others
spec:
  rules:
  - name: update-secret
    match:
      any:
      - resources:
          kinds: [ConfigMap]
          selector:
            matchLabels:
              team: platform
    mutate:
      targets:
      - apiVersion: v1
        kind: Secret
        name: other
        namespace: default
      patchStrategicMerge:
        metadata:
          labels:
            touched: "true"
`

func TestExistingObjectMutationIsNamedInAnyPolicyOrder(t *testing.T) {
	t.Parallel()

	existing := policy(t, existingAfterLabel)
	label := policy(t, sprintf(conditionalMutation, "true"))

	for name, policies := range map[string][]kyvernov1.PolicyInterface{
		"label first":    {label, existing},
		"existing first": {existing, label},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			_, violations, err := kyvernopolicy.NewEngine(policies, nil).
				EvaluateAdmission(t.Context(), configMap("default", nil), nil)
			require.NoError(t, err)
			requireOneUnsupported(t, violations, "update-secret", "existing cluster resources")
		})
	}
}

const imageDigestPolicy = `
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
      mutateDigest: %s
`

func TestImageDigestMutationIsNamed(t *testing.T) {
	t.Parallel()

	evaluate := func(mutateDigest string) []kyvernopolicy.Violation {
		_, violations, err := kyvernopolicy.NewEngine([]kyvernov1.PolicyInterface{
			policy(t, sprintf(imageDigestPolicy, mutateDigest)),
		}, nil).EvaluateAdmission(t.Context(), configMap("default", nil), nil)
		require.NoError(t, err)

		return violations
	}

	requireOneUnsupported(t, evaluate("true"), "pin", "image registry")
	assert.Empty(t, evaluate("false"))
}

func TestUnsupportedMutatingPolicy(t *testing.T) {
	t.Parallel()

	violation, found := kyvernopolicy.UnsupportedMutatingPolicy(map[string]any{
		"apiVersion": "policies.kyverno.io/v1",
		"kind":       "NamespacedMutatingPolicy",
		"metadata":   map[string]any{"name": "add-team", "namespace": "default"},
	})
	require.True(t, found)
	assert.Equal(t, "default/add-team", violation.Policy)
	assert.True(t, violation.Unsupported)

	_, found = kyvernopolicy.UnsupportedMutatingPolicy(configMap("default", nil))
	assert.False(t, found)
}
