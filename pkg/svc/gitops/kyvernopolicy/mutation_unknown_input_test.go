package kyvernopolicy_test

import (
	"cmp"
	"encoding/json"
	"strings"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/svc/gitops/kyvernopolicy"
	kyvernov1 "github.com/kyverno/kyverno/api/kyverno/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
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

type requesterCase struct {
	match, exclude, value string
	identity              *kyvernopolicy.Identity
	applied               string
}

func requesterCases() map[string]requesterCase {
	const adminRole = "clusterRoles: [cluster-admin]"

	bob := "subjects: [{kind: User, name: bob}]"
	known := &kyvernopolicy.Identity{Username: "bob", Groups: []string{"system:authenticated"}}

	return map[string]requesterCase{
		"user name without identity": {value: "{{ request.userInfo.username }}"},
		"user name with default":     {value: "{{ request.userInfo.username || 'x' }}"},
		"quoted user info":           {value: "{{ request.\\\"userInfo\\\".username || 'x' }}"},
		"spaced user info":           {value: "{{ request . userInfo . username || 'x' }}"},
		"selected user info":         {value: "{{ request.[userInfo.username][0] || 'x' }}"},
		"whole request":              {value: "{{ to_string(request) }}"},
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
		"quoted roles with identity": {
			value:    "{{ request.\\\"clusterRoles\\\"[0] || 'x' }}",
			identity: known,
		},
		"piped user info with identity": {
			value:    "{{ request.userInfo | uid || 'x' }}",
			identity: known,
		},
		"grouped user info with identity": {
			value:    "{{ (request.userInfo).uid || 'x' }}",
			identity: known,
		},
		"request in a hash with identity": {
			value:    "{{ {a: request}.a.uid || 'x' }}",
			identity: known,
		},
		"match role with identity":    {match: adminRole, value: "a", identity: known},
		"exclude role with identity":  {exclude: adminRole, value: "a", identity: known},
		"match subject":               {match: bob, value: "a"},
		"match subject with identity": {match: bob, value: "a", identity: known, applied: "a"},
		"defaulted request name":      {value: "{{ request.name || 'x' }}"},
		"defaulted request kind":      {value: "{{ request.kind.kind || 'x' }}"},
		"defaulted request resource":  {value: "{{ request.\\\"resource\\\".resource || 'x' }}"},
		"whole request before and":    {value: "{{ request&&'x' }}"},
		"literal request field":       {value: "request.name", applied: "request.name"},
		"literal user info": {
			value:   "request.userInfo.uid",
			applied: "request.userInfo.uid",
		},
		"known request namespace": {
			value:   "{{ request.namespace || 'x' }}",
			applied: "default",
		},
		"object field of similar name": {
			value:   "{{ request.object.serviceAccountName || 'a' }}",
			applied: "a",
		},
	}
}

func TestMutationDependingOnUnknownRequesterIsNamed(t *testing.T) {
	t.Parallel()

	for name, testCase := range requesterCases() {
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

const labelFromLabelMutation = `
apiVersion: kyverno.io/v1
kind: Policy
metadata:
  name: label-from-label
  namespace: default
spec:
  rules:
  - name: derived
    match:
      any:
      - resources:
          kinds: [ConfigMap]
    %s
    mutate:
      %s
`

type dependentCase struct {
	rule, mutate string
	applied      bool
}

func dependentCases() map[string]dependentCase {
	const fixed = "patchStrategicMerge: {metadata: {labels: {derived: fixed}}}"

	return map[string]dependentCase{
		"fixed value": {mutate: fixed, applied: true},
		"excluded by label": {
			rule:   "exclude: {any: [{resources: {selector: {matchLabels: {first: x}}}}]}",
			mutate: fixed,
		},
		"precondition": {
			rule: "preconditions: {all: [{key: '{{ request.object.metadata.name }}', " +
				"operator: Equals, value: example}]}",
			mutate: fixed,
		},
		"variable": {
			mutate: "patchStrategicMerge: {metadata: {labels: {derived: '{{ request.object.metadata.name }}'}}}",
		},
		"add if absent": {
			mutate: "patchStrategicMerge: {metadata: {labels: {+(derived): fixed}}}",
		},
		"global anchor": {
			mutate: "patchStrategicMerge: {metadata: {<(name): other, labels: {derived: fixed}}}",
		},
		"add operation": {
			mutate:  `patchesJson6902: '[{"op": "add", "path": "/metadata/labels/derived", "value": "fixed"}]'`,
			applied: true,
		},
		"positional add operation": {
			mutate: `patchesJson6902: '[{"op": "add", "path": "/data/list/0", "value": "x"}]'`,
		},
		"replace operation": {
			mutate: "patchesJson6902: '[{op: replace, path: /metadata/name, value: x}]'",
		},
		"foreach": {
			mutate: "foreach: [{list: \"['x']\", " + fixed + "}]",
		},
	}
}

func TestRulesDependingOnAnUnknownObjectAreNamed(t *testing.T) {
	t.Parallel()

	for name, testCase := range dependentCases() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			engine := kyvernopolicy.NewEngine([]kyvernov1.PolicyInterface{
				policy(
					t,
					sprintf(contextMutation, "configMap: {name: teams, namespace: default}", ""),
				),
				policy(t, sprintf(labelFromLabelMutation, testCase.rule, testCase.mutate)),
			}, nil)

			mutated, violations, err := engine.EvaluateAdmission(
				t.Context(), configMap("default", nil), nil,
			)
			require.NoError(t, err)

			if testCase.applied {
				require.Len(t, violations, 1)
				assert.Equal(t, map[string]string{"derived": "fixed"}, labelsOf(t, mutated))

				return
			}

			require.Len(t, violations, 2)
			assert.Equal(t, "derived", violations[1].Rule)
			assert.True(t, violations[1].Unsupported)
			assert.Empty(t, labelsOf(t, mutated))
		})
	}
}

func TestNamespaceWithUnknownMutationHasUnknownLabels(t *testing.T) {
	t.Parallel()

	labelRequester := policy(t, `
apiVersion: kyverno.io/v1
kind: ClusterPolicy
metadata:
  name: label-requester
spec:
  rules:
  - name: requester
    match:
      any:
      - resources:
          kinds: [Namespace]
    mutate:
      patchStrategicMerge:
        metadata:
          labels:
            requester: "{{ request.userInfo.username }}"
`)
	identity := &kyvernopolicy.Identity{Username: "bob"}
	engine := kyvernopolicy.NewEngine([]kyvernov1.PolicyInterface{labelRequester}, nil)

	var named []string

	warn := func(doc map[string]any, violation kyvernopolicy.Violation) {
		name, _ := kyvernopolicy.NamespaceDocumentName(doc)
		named = append(named, name+"/"+violation.Rule)
	}

	// The source that renders the imported Namespace has admitted it already.
	admitted, err := engine.AdmitNamespaces(
		t.Context(),
		[]map[string]any{namespace("own", nil), configMap("own", nil)},
		[]map[string]any{namespace("imported", map[string]any{"env": "prod"})},
		identity,
		warn,
	)
	require.NoError(t, err)
	require.Len(t, admitted, 2)
	assert.Equal(t, map[string]string{"requester": "bob"}, labelsOf(t, admitted[0]))
	assert.Equal(t, map[string]string{"env": "prod"}, labelsOf(t, admitted[1]))
	assert.Empty(t, named)

	admitted, err = engine.AdmitNamespaces(
		t.Context(), []map[string]any{namespace("own", nil)}, nil, nil, warn,
	)
	require.NoError(t, err)
	assert.Empty(t, admitted)
	assert.Equal(t, []string{"own/requester"}, named)
}

// A source can render one Namespace twice with the same labels but other differences, and
// a mutation can turn those into different labels. Neither result is then known.
func TestNamespaceVariantsThatAreAdmittedDifferentlyHaveUnknownLabels(t *testing.T) {
	t.Parallel()

	engine := kyvernopolicy.NewEngine([]kyvernov1.PolicyInterface{policy(t, `
apiVersion: kyverno.io/v1
kind: ClusterPolicy
metadata:
  name: tier-from-annotation
spec:
  rules:
  - name: tier
    match:
      any:
      - resources:
          kinds: [Namespace]
          annotations: {tier: prod}
    mutate:
      patchStrategicMerge:
        metadata:
          labels:
            tier: prod
`)}, nil)

	annotated := func(name, tier string) map[string]any {
		doc := namespace(name, nil)
		require.NoError(t, unstructured.SetNestedField(
			doc, tier, "metadata", "annotations", "tier",
		))

		return doc
	}

	admitted, err := engine.AdmitNamespaces(
		t.Context(),
		[]map[string]any{
			annotated("disputed", "prod"), annotated("disputed", "dev"),
			annotated("agreed", "dev"), annotated("agreed", "test"),
		},
		nil,
		nil,
		nil,
	)
	require.NoError(t, err)
	require.Len(t, admitted, 1)

	name, _ := kyvernopolicy.NamespaceDocumentName(admitted[0])
	assert.Equal(t, "agreed", name)
}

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

// A manifest can leave the Namespace out and get the one it is applied with.
func TestMutationReadingAnUndeclaredNamespaceIsNamed(t *testing.T) {
	t.Parallel()

	for name, testCase := range map[string]struct {
		value, applied string
	}{
		"request namespace":  {value: "{{ request.namespace || 'x' }}"},
		"object namespace":   {value: "{{ request.object.metadata.namespace || 'x' }}"},
		"piped metadata":     {value: "{{ request.object.metadata | namespace || 'x' }}"},
		"piped object":       {value: "{{ request.object | metadata.namespace || 'x' }}"},
		"metadata in a hash": {value: "{{ {m: request.object.metadata}.m.namespace || 'x' }}"},
		"object projection":  {value: "{{ request.object.[metadata.namespace][0] || 'x' }}"},
		"escaped namespace":  {value: "{{ request.\\\"na\\\\u006despace\\\" || 'x' }}"},
		"other metadata":     {value: "{{ request.object.metadata.name || 'x' }}", applied: "settings"},
		"fixed value":        {value: "a", applied: "a"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			object := configMap("", nil)
			unstructured.RemoveNestedField(object, "metadata", "namespace")

			engine := kyvernopolicy.NewEngine([]kyvernov1.PolicyInterface{policy(t, sprintf(
				requesterMutation, "", "", testCase.value,
			))}, nil)
			mutated, violations, err := engine.EvaluateAdmission(t.Context(), object, nil)
			require.NoError(t, err)

			if testCase.applied == "" {
				requireOneUnsupported(t, violations, "add-team", "unknown offline")
				assert.Empty(t, labelsOf(t, mutated))

				return
			}

			assert.Empty(t, violations)
			assert.Equal(t, map[string]string{"team": testCase.applied}, labelsOf(t, mutated))
		})
	}
}

const undeclaredNamespaceMutation = `
apiVersion: kyverno.io/v1
kind: %s
metadata:
  name: team%s
spec:
  webhookConfiguration:
    matchConditions:
    - name: condition
      expression: "%s"
  rules:
  - name: add-team
    match:
      any:
      - resources: {%s}
    exclude:
      any:
      - resources: {%s}
    mutate:
      patchStrategicMerge:
        metadata:
          %s
          labels:
            team: added
`

type undeclaredCase struct {
	kind, namespace, condition, match, exclude, patch string
	clusterScoped                                     bool
	applied                                           bool
}

func undeclaredCases() map[string]undeclaredCase {
	return map[string]undeclaredCase{
		"no namespace read":  {applied: true},
		"matched namespace":  {match: "namespaces: [prod]"},
		"excluded namespace": {exclude: "namespaces: [prod]"},
		"any namespace":      {match: "namespaces: ['*']", applied: true},
		"matched namespace label": {
			match: "kinds: [ConfigMap], namespaceSelector: {matchLabels: {env: prod}}",
		},
		"excluded namespace label": {
			exclude: "kinds: [ConfigMap], namespaceSelector: {matchLabels: {env: prod}}",
		},
		"policy of a namespace":       {kind: "Policy", namespace: ", namespace: prod"},
		"namespace anchor":            {patch: "(namespace): '?*'"},
		"request namespace condition": {condition: "request.namespace == ''"},
		"object namespace condition":  {condition: "!has(object.metadata.namespace)"},
		"request object condition":    {condition: "!has(request.object.metadata.namespace)"},
		"whole metadata condition":    {condition: "!('namespace' in object.metadata)"},
		"other object condition": {
			condition: "object.metadata.name != ''",
			applied:   true,
		},
		"excluded namespace, cluster scope": {
			exclude:       "namespaces: [prod]",
			clusterScoped: true,
			applied:       true,
		},
		"excluded namespace label, cluster scope": {
			exclude:       "namespaceSelector: {matchLabels: {env: prod}}",
			clusterScoped: true,
			applied:       true,
		},
		"namespace condition, cluster scope": {
			condition: "!has(request.namespace)", clusterScoped: true, applied: true,
		},
	}
}

// Kyverno decides these with the Namespace that the cluster fills in, so the empty one in
// the document must neither apply nor drop the rule.
func TestRuleDecidedByAnUndeclaredNamespaceIsNamed(t *testing.T) {
	t.Parallel()

	for name, testCase := range undeclaredCases() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			object := configMap("", nil)
			unstructured.RemoveNestedField(object, "metadata", "namespace")

			if testCase.clusterScoped {
				object["apiVersion"] = "rbac.authorization.k8s.io/v1"
				object["kind"] = "ClusterRole"
			}

			engine := kyvernopolicy.NewEngine([]kyvernov1.PolicyInterface{policy(t, sprintf(
				undeclaredNamespaceMutation,
				cmp.Or(testCase.kind, "ClusterPolicy"),
				strings.ReplaceAll(testCase.namespace, ", ", "\n  "),
				cmp.Or(testCase.condition, "true"),
				cmp.Or(testCase.match, "kinds: [ConfigMap, ClusterRole]"),
				cmp.Or(testCase.exclude, "kinds: [Secret]"),
				testCase.patch,
			))}, nil)
			mutated, violations, err := engine.EvaluateAdmission(t.Context(), object, nil)
			require.NoError(t, err)

			if testCase.applied {
				assert.Empty(t, violations)
				assert.Equal(t, map[string]string{"team": "added"}, labelsOf(t, mutated))

				return
			}

			requireOneUnsupported(t, violations, "add-team", "")
			assert.Empty(t, labelsOf(t, mutated))
		})
	}
}
