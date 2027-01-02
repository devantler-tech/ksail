package workload_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// validateKyvernoPolicies runs the real policy evaluation with one local schema that
// accepts every kind, so these tests need no schema registry.
func validateKyvernoPolicies(t *testing.T, args ...string) (string, error) {
	t.Helper()

	schema := filepath.Join(t.TempDir(), "any.json")
	require.NoError(t, os.WriteFile(schema, []byte("{}"), 0o600))

	return runValidate(t, append(
		args, "--kyverno-policies", "--schema-location-mode", "only", "--schema-location", schema,
	)...)
}

const configMapTeamMutation = `apiVersion: kyverno.io/v1
kind: ClusterPolicy
metadata:
  name: add-team-label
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

func TestValidateKyvernoMutatesConfigMapBeforeValidation(t *testing.T) {
	t.Parallel()

	policies := requireTeamLabelPolicy("Enforce") + "---\n" +
		requireTeamLabelValidatingPolicy("Deny") + "---\n" + configMapTeamMutation
	dir := writeKyvernoKustomization(t, policies, false)

	out, err := validateKyvernoPolicies(t, dir)
	require.NoError(t, err)
	assert.NotContains(t, out, "not evaluable offline")
}

const podTeamPolicies = `apiVersion: kyverno.io/v1
kind: ClusterPolicy
metadata:
  name: require-team-label
spec:
  rules:
    - name: check-team
      match:
        any:
          - resources:
              kinds: [Pod]
      validate:
        failureAction: Enforce
        message: Pods must carry a team label
        pattern:
          metadata:
            labels:
              team: platform
---
apiVersion: kyverno.io/v1
kind: ClusterPolicy
metadata:
  name: add-team-to-pod
  annotations:
    pod-policies.kyverno.io/autogen-controllers: none
spec:
  rules:
    - name: add-team
      match:
        any:
          - resources:
              kinds: [Pod]
      mutate:
        patchStrategicMerge:
          metadata:
            labels:
              team: platform
`

const podAndDeployment = `apiVersion: v1
kind: Pod
metadata:
  name: standalone
  namespace: default
spec:
  containers:
    - name: app
      image: nginx:stable
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: controller
  namespace: default
spec:
  selector:
    matchLabels:
      app: example
  template:
    metadata:
      labels:
        app: example
    spec:
      containers:
        - name: app
          image: nginx:stable
`

func TestValidateKyvernoKeepsPodMutationOffController(t *testing.T) {
	t.Parallel()

	dir := writeKyvernoKustomization(t, podTeamPolicies, false)
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "configmap.yaml"), []byte(podAndDeployment), 0o600,
	))

	_, err := validateKyvernoPolicies(t, dir)
	require.ErrorContains(
		t, err, `rule "autogen-check-team" failed for Deployment/default/controller`,
	)
	assert.NotContains(t, err.Error(), "Pod/default/standalone")
}

func TestValidateKyvernoNamesUnsupportedExistingObjectMutation(t *testing.T) {
	t.Parallel()

	const mutation = `apiVersion: kyverno.io/v1
kind: ClusterPolicy
metadata:
  name: add-team-to-other-object
spec:
  rules:
    - name: add-team-to-target
      match:
        any:
          - resources:
              kinds: [ConfigMap]
      mutate:
        targets:
          - apiVersion: v1
            kind: ConfigMap
            namespace: default
            name: another-config
        patchStrategicMerge:
          metadata:
            labels:
              team: platform
`

	dir := writeKyvernoKustomization(t, mutation, false)

	out, err := validateKyvernoPolicies(t, dir)
	require.NoError(t, err)
	assert.Contains(
		t, out, `policy "add-team-to-other-object" rule "add-team-to-target" not evaluable offline`,
	)
}

const namespaceLabelMutation = `apiVersion: kyverno.io/v1
kind: ClusterPolicy
metadata:
  name: label-namespaces
spec:
  rules:
    - name: add-env
      match:
        any:
          - resources:
              kinds: [Namespace]
      mutate:
        patchStrategicMerge:
          metadata:
            labels:
              env: prod
`

const teamRequiredInProd = `apiVersion: kyverno.io/v1
kind: ClusterPolicy
metadata:
  name: require-team-in-prod
spec:
  rules:
    - name: check-team
      match:
        any:
          - resources:
              kinds: [ConfigMap]
              namespaceSelector:
                matchLabels:
                  env: prod
      validate:
        failureAction: Enforce
        message: ConfigMaps in prod must carry a team label
        pattern:
          metadata:
            labels:
              team: "?*"
`

const teamRequiredInProdCEL = `apiVersion: policies.kyverno.io/v1
kind: ValidatingPolicy
metadata:
  name: require-team-in-prod-cel
spec:
  validationActions: [Deny]
  matchConstraints:
    namespaceSelector:
      matchLabels:
        env: prod
    resourceRules:
      - apiGroups: [""]
        apiVersions: [v1]
        operations: [CREATE]
        resources: [configmaps]
  validations:
    - expression: "has(object.metadata.labels) && 'team' in object.metadata.labels"
      message: ConfigMaps in prod must carry a team label
`

func TestValidateKyvernoSelectsOnMutatedNamespaceLabels(t *testing.T) {
	t.Parallel()

	namespace := "---\napiVersion: v1\nkind: Namespace\nmetadata:\n  name: default\n"

	for name, required := range map[string]string{
		"require-team-in-prod":     teamRequiredInProd,
		"require-team-in-prod-cel": teamRequiredInProdCEL,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			withoutMutation := writeKyvernoKustomization(t, required+namespace, false)
			_, err := validateKyvernoPolicies(t, withoutMutation)
			require.NoError(t, err)

			mutated := writeKyvernoKustomization(
				t, required+"---\n"+namespaceLabelMutation+namespace, false,
			)
			_, err = validateKyvernoPolicies(t, mutated)
			require.ErrorContains(t, err, name)
		})
	}
}

const namespaceWithInitialOwner = `apiVersion: v1
kind: Namespace
metadata:
  name: apps
  labels:
    env: prod
    owner: initial
`

const fixedNamespaceOwnerMutation = `apiVersion: kyverno.io/v1
kind: ClusterPolicy
metadata:
  name: set-namespace-owner
spec:
  background: false
  rules:
    - name: set-owner
      match:
        any:
          - resources:
              kinds: [Namespace]
      context:
        - name: settings
          configMap: {name: owner-settings, namespace: default}
      preconditions:
        all:
          - key: "{{ settings.data.enabled }}"
            operator: Equals
            value: "true"
      mutate:
        patchStrategicMerge:
          metadata:
            labels:
              owner: overridden
`

// A fixed write to owner leaves env usable by classic selectors across outputs
// when exactly one kustomization renders the Namespace.
func TestValidateKyvernoSharesKnownNamespaceLabelsAfterOmittedMutation(t *testing.T) {
	t.Parallel()

	ownerPolicy := strings.NewReplacer(
		"require-team-in-prod", "require-team-for-initial-owner",
		"env: prod", "owner: initial",
		"in prod", "with an initial owner",
	).Replace(teamRequiredInProd)

	for _, test := range []struct{ name, secondEnv string }{
		{name: "single Namespace"},
		{name: "duplicate Namespace", secondEnv: "prod"},
		{name: "conflicting Namespace", secondEnv: "dev"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			layers := map[string]map[string]string{
				"namespaces": {
					"namespace.yaml": namespaceWithInitialOwner,
					"mutation.yaml":  fixedNamespaceOwnerMutation,
				},
				"apps": {
					"env-policy.yaml":   teamRequiredInProd,
					"owner-policy.yaml": ownerPolicy,
					"configmap.yaml":    unlabelledConfigMap,
				},
			}
			if test.secondEnv != "" {
				layers["other-namespaces"] = map[string]string{
					"namespace.yaml": strings.Replace(
						namespaceWithInitialOwner, "env: prod", "env: "+test.secondEnv, 1,
					),
				}
			}

			out, err := validateKyvernoPolicies(t, writeLayers(t, layers))
			assert.Contains(
				t,
				out,
				`policy "set-namespace-owner" rule "set-owner" not evaluable offline`,
			)
			assert.Contains(t, out, `policy "require-team-for-initial-owner" rule "check-team" `+
				`not evaluable offline for ConfigMap/apps/app-config`)

			const envFinding = `policy "require-team-in-prod" rule "check-team" `
			if test.secondEnv == "" {
				require.ErrorContains(t, err, envFinding+`failed for ConfigMap/apps/app-config`)
				assert.NotContains(t, err.Error(), `policy "require-team-for-initial-owner"`)

				return
			}

			require.NoError(t, err)
			assert.Contains(
				t,
				out,
				envFinding+`not evaluable offline for ConfigMap/apps/app-config`,
			)
		})
	}
}

func TestValidateKyvernoWarnsForMutationsItCannotEvaluate(t *testing.T) {
	t.Parallel()

	policies := `apiVersion: kyverno.io/v1
kind: ClusterPolicy
metadata:
  name: owner-from-configmap
spec:
  rules:
    - name: add-owner
      match:
        any:
          - resources:
              kinds: [ConfigMap]
      context:
        - name: src
          configMap: {name: owners, namespace: default}
      mutate:
        patchStrategicMerge:
          metadata:
            labels:
              owner: "{{ src.data.owner }}"
---
apiVersion: policies.kyverno.io/v1
kind: MutatingPolicy
metadata:
  name: cel-mutation
spec: {}
`

	out, err := validateKyvernoPolicies(
		t, writeKyvernoKustomization(t, policies, false),
	)
	require.NoError(t, err)
	assert.Contains(t, out, `policy "owner-from-configmap" rule "add-owner" not evaluable offline`)
	assert.Contains(t, out, `policy "cel-mutation" not evaluable offline`)
}

const namespaceLabelFromConfigMap = `apiVersion: kyverno.io/v1
kind: ClusterPolicy
metadata:
  name: label-namespaces-from-configmap
spec:
  rules:
    - name: add-env
      match:
        any:
          - resources:
              kinds: [Namespace]
      context:
        - name: src
          configMap: {name: environments, namespace: default}
      mutate:
        patchStrategicMerge:
          metadata:
            labels:
              env: "{{ src.data.env }}"
`

func TestValidateKyvernoNamesNamespaceMutationWhenNamespacesAreSkipped(t *testing.T) {
	t.Parallel()

	dir := writeKyvernoKustomization(
		t, teamRequiredInProd+"---\n"+namespaceLabelFromConfigMap+
			"---\napiVersion: v1\nkind: Namespace\nmetadata:\n  name: default\n", false,
	)

	for _, args := range [][]string{nil, {"--skip-kinds", "Namespace"}} {
		out, err := validateKyvernoPolicies(t, append([]string{dir}, args...)...)
		require.NoError(t, err)
		assert.Contains(
			t, out, `policy "label-namespaces-from-configmap" rule "add-env" not evaluable offline`,
		)
	}
}

func TestValidateKyvernoNamesMutatingPolicyWithoutOtherPolicies(t *testing.T) {
	t.Parallel()

	out, err := validateKyvernoPolicies(
		t,
		writeKyvernoKustomization(t, `apiVersion: policies.kyverno.io/v1
kind: MutatingPolicy
metadata:
  name: only-policy
spec: {}
`, false),
	)
	require.NoError(t, err)
	assert.Contains(t, out, `policy "only-policy" not evaluable offline`)
}
