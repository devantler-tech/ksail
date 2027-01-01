package workload_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// requireTeamLabelPolicy is a ClusterPolicy requiring a `team` label on
// ConfigMaps, with the given validationFailureAction.
func requireTeamLabelPolicy(action string) string {
	return `apiVersion: kyverno.io/v1
kind: ClusterPolicy
metadata:
  name: require-team-label
spec:
  validationFailureAction: ` + action + `
  rules:
    - name: check-team
      match:
        any:
          - resources:
              kinds:
                - ConfigMap
      validate:
        message: "ConfigMaps must carry a team label"
        pattern:
          metadata:
            labels:
              team: "?*"
`
}

// writeKyvernoKustomization writes a kustomization whose output holds policy and
// a ConfigMap (labelled team=platform when labelled is true), and returns its
// directory. The policy ships in the same output as the resource it governs.
func writeKyvernoKustomization(t *testing.T, policy string, labelled bool) string {
	t.Helper()

	dir := t.TempDir()

	labels := ""
	if labelled {
		labels = "\n  labels:\n    team: platform"
	}

	files := map[string]string{
		"kustomization.yaml": `apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
resources:
  - policy.yaml
  - configmap.yaml
`,
		"policy.yaml": policy,
		"configmap.yaml": `apiVersion: v1
kind: ConfigMap
metadata:
  name: app-config
  namespace: default` + labels + `
data:
  key: value
`,
	}

	for name, content := range files {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600))
	}

	return dir
}

func TestValidateKyvernoWarnsWhenRequesterCouldBeExcluded(t *testing.T) {
	t.Parallel()

	policy := strings.Replace(
		requireTeamLabelPolicy("Enforce"),
		"      validate:\n",
		`      exclude:
        any:
          - subjects:
              - kind: ServiceAccount
                name: kustomize-controller
                namespace: flux-system
      validate:
`,
		1,
	)
	dir := writeKyvernoKustomization(t, policy, false)

	output, err := validateKyvernoPolicies(t, dir)
	require.NoError(t, err)
	assert.Contains(
		t,
		output,
		`policy "require-team-label" rule "check-team" not evaluable offline`,
	)
	assert.Contains(t, output, "admission requester is unknown, so a subject exclusion may apply")
}

const apiCallFixturePolicy = `apiVersion: kyverno.io/v1
kind: ClusterPolicy
metadata:
  name: require-retirement-baseline
spec:
  failurePolicy: Fail
  validationFailureAction: Enforce
  rules:
    - name: check-retirement
      match:
        any:
          - resources:
              kinds: [ConfigMap]
      context:
        - name: retirement
          apiCall:
            urlPath: /api/v1/namespaces/arc-runners
            jmesPath: metadata.annotations.state
      validate:
        message: retirement state must be baseline
        deny:
          conditions:
            any:
              - key: "{{ retirement }}"
                operator: NotEquals
                value: baseline
`

const apiCallFixture = `apiVersion: ksail.dev/v1alpha1
kind: KyvernoAPICallResponses
responses:
  - method: GET
    urlPath: /api/v1/namespaces/arc-runners
    body:
      metadata:
        annotations:
          state: baseline
`

// TestValidateKyvernoAPICallResponsesFlag exercises the CLI's working-directory fixture override.
//
//nolint:paralleltest // A fixture path resolves against the working directory.
func TestValidateKyvernoAPICallResponsesFlag(t *testing.T) {
	dir := writeKyvernoKustomization(t, apiCallFixturePolicy, false)
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "api-responses.yaml"),
		[]byte(apiCallFixture),
		0o600,
	))
	t.Chdir(dir)

	_, err := runValidate(
		t,
		dir,
		"--kyverno-policies",
		"--kyverno-api-call-responses",
		"api-responses.yaml",
	)
	require.NoError(t, err)
}

// TestValidateKyvernoAPICallResponsesFromConfig exercises repository-declared offline responses.
//
//nolint:paralleltest // The configuration loader discovers ksail.yaml from the working directory.
func TestValidateKyvernoAPICallResponsesFromConfig(t *testing.T) {
	dir := writeKyvernoKustomization(t, apiCallFixturePolicy, false)
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "api-responses.yaml"),
		[]byte(apiCallFixture),
		0o600,
	))
	writeAPICallFixtureConfig(t, dir, "api-responses.yaml")
	t.Chdir(dir)

	_, err := runValidate(t, dir)
	require.NoError(t, err)
}

// A configured fixture path names the same file whichever directory is
// validated: it resolves against the working directory, not the validated path.
//
//nolint:paralleltest // The configuration loader discovers ksail.yaml from the working directory.
func TestValidateKyvernoAPICallResponsesFromConfigForAnotherPath(t *testing.T) {
	project := t.TempDir()
	fixtureDir := filepath.Join(project, "validation")
	require.NoError(t, os.MkdirAll(fixtureDir, 0o750))
	require.NoError(t, os.WriteFile(
		filepath.Join(fixtureDir, "kyverno-api-responses.yaml"),
		[]byte(apiCallFixture),
		0o600,
	))
	writeAPICallFixtureConfig(t, project, "validation/kyverno-api-responses.yaml")

	workload := writeKyvernoKustomization(t, apiCallFixturePolicy, false)
	t.Chdir(project)

	_, err := runValidate(t, workload)
	require.NoError(t, err)
}

// The fixture is only read by the Kyverno pass over a directory, so a run that
// has no such pass does not load it, and a missing fixture cannot fail it.
func TestValidateKyvernoAPICallResponsesUnusedIsNotLoaded(t *testing.T) {
	t.Parallel()

	dir := writeKyvernoKustomization(t, requireTeamLabelPolicy("Enforce"), true)
	missing := filepath.Join(t.TempDir(), "missing.yaml")
	schemaLocation, err := filepath.Abs(filepath.Join(
		"testdata", "schema-selection", "{{.ResourceKind}}-{{.ResourceAPIVersion}}.json",
	))
	require.NoError(t, err)

	commonArgs := []string{
		"--schema-location-mode", "only", "--schema-location", schemaLocation,
		"--ignore-missing-schemas=false", "--kyverno-api-call-responses", missing,
	}

	_, err = runValidate(
		t,
		append([]string{dir, "--skip-kinds", "ClusterPolicy"}, commonArgs...)...)
	require.NoError(t, err, "Kyverno policies are off, so the fixture is unused")

	const advice = "Validate a directory containing a kustomization"

	file := filepath.Join(dir, "configmap.yaml")

	out, err := runValidate(t, append([]string{file, "--kyverno-policies"}, commonArgs...)...)
	require.NoError(t, err, "a single-file target has no Kyverno pass, so the fixture is unused")
	assert.Contains(t, out, advice)

	out, err = runValidate(t, append([]string{file}, commonArgs...)...)
	require.NoError(t, err)
	assert.NotContains(t, out, advice)

	out, err = runValidate(t, append([]string{file, "--kyverno-policies=false"}, commonArgs...)...)
	require.NoError(t, err)
	assert.NotContains(t, out, advice)

	invalid := filepath.Join(t.TempDir(), "invalid.yaml")
	require.NoError(t, os.WriteFile(invalid, []byte(`apiVersion: v1
kind: ConfigMap
metadata:
  name: invalid-config
immutable: invalid
`), 0o600))

	out, err = runValidate(t, append([]string{invalid, "--kyverno-policies"}, commonArgs...)...)
	require.ErrorContains(t, err, "immutable")
	assert.Contains(t, out, advice)
}

// writeAPICallFixtureConfig declares Kyverno evaluation and a fixture path for CLI scenarios.
func writeAPICallFixtureConfig(t *testing.T, dir, fixturePath string) {
	t.Helper()

	require.NoError(t, os.WriteFile(filepath.Join(dir, "ksail.yaml"), []byte(`
apiVersion: ksail.io/v1alpha1
kind: Cluster
metadata:
  name: fixture-test
spec:
  cluster:
    policyEngine: Kyverno
  workload:
    validation:
      kyvernoApiCallResponses: `+fixturePath+`
`), 0o600))
}

func TestValidateKyvernoPoliciesOffByDefault(t *testing.T) {
	t.Parallel()

	dir := writeKyvernoKustomization(t, requireTeamLabelPolicy("Enforce"), false)

	out, err := runValidate(t, dir)
	require.NoError(t, err, "without --kyverno-policies the policy must not be evaluated")
	assert.NotContains(t, out, "require-team-label")
}

func TestValidateKyvernoEnforceViolationFails(t *testing.T) {
	t.Parallel()

	dir := writeKyvernoKustomization(t, requireTeamLabelPolicy("Enforce"), false)

	_, err := runValidate(t, dir, "--kyverno-policies")
	require.Error(t, err, "an enforced policy failure must fail validation")
	require.ErrorContains(t, err, "kyverno policy violation")
	require.ErrorContains(t, err, `policy "require-team-label" rule "check-team" failed`)
	require.ErrorContains(t, err, "ConfigMap/default/app-config", "the failure names the resource")
	require.ErrorContains(t, err, "ConfigMaps must carry a team label", "the rule message surfaces")
}

func TestValidateKyvernoAuditViolationWarns(t *testing.T) {
	t.Parallel()

	dir := writeKyvernoKustomization(t, requireTeamLabelPolicy("Audit"), false)

	out, err := runValidate(t, dir, "--kyverno-policies")
	require.NoError(t, err, "an audit-only failure must not fail validation")
	assert.Contains(t, out, "Kyverno policy warning", "the audit failure is reported")
	assert.Contains(t, out, `rule "check-team" failed (audit)`)
}

func TestValidateKyvernoSatisfiedPolicyPasses(t *testing.T) {
	t.Parallel()

	dir := writeKyvernoKustomization(t, requireTeamLabelPolicy("Enforce"), true)

	out, err := runValidate(t, dir, "--kyverno-policies")
	require.NoError(t, err, "a document satisfying the policy passes")
	assert.NotContains(t, out, "Kyverno policy warning")
}

func TestValidateKyvernoSkippedKindIsNotEvaluated(t *testing.T) {
	t.Parallel()

	dir := writeKyvernoKustomization(t, requireTeamLabelPolicy("Enforce"), false)

	_, err := runValidate(t, dir, "--kyverno-policies", "--skip-kinds", "ConfigMap")
	require.NoError(t, err, "a kind excluded from validation cannot surface a policy failure")
}

func TestValidateKyvernoMalformedPolicyFails(t *testing.T) {
	t.Parallel()

	malformed := `apiVersion: kyverno.io/v1
kind: ClusterPolicy
metadata:
  name: broken
spec:
  rules: "not-a-list"
`
	dir := writeKyvernoKustomization(t, malformed, false)

	// Skipping ClusterPolicy keeps kubeconform from rejecting the schema first.
	// Policies are still collected under skip-kinds, so the load failure is ours.
	_, err := runValidate(t, dir, "--kyverno-policies", "--skip-kinds", "ClusterPolicy")
	require.Error(t, err, "a policy that cannot be loaded must not read as a clean run")
	require.ErrorContains(t, err, "load Kyverno policy")
}

// A Namespace is an object the cluster admits like any other, so a policy that
// matches Namespaces is evaluated against the rendered Namespace — the admission
// a real cluster would perform on create. Skipping the kind excludes it as a
// target while it stays available as namespace context.
func TestValidateKyvernoNamespaceIsEvaluatedUnlessSkipped(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	files := map[string]string{
		"kustomization.yaml": `apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
resources:
  - policy.yaml
  - namespace.yaml
`,
		"policy.yaml": `apiVersion: kyverno.io/v1
kind: ClusterPolicy
metadata:
  name: require-pod-security-label
spec:
  validationFailureAction: Enforce
  rules:
    - name: check-enforce-label
      match:
        any:
          - resources:
              kinds:
                - Namespace
      validate:
        message: "Namespaces must set a pod-security enforce level"
        pattern:
          metadata:
            labels:
              pod-security.kubernetes.io/enforce: "?*"
`,
		"namespace.yaml": `apiVersion: v1
kind: Namespace
metadata:
  name: apps
`,
	}

	for name, content := range files {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600))
	}

	_, err := runValidate(t, dir, "--kyverno-policies")
	require.Error(t, err, "an enforced Namespace policy failure must fail validation")
	require.ErrorContains(
		t,
		err,
		`policy "require-pod-security-label" rule "check-enforce-label" failed`,
	)
	require.ErrorContains(t, err, "Namespace/apps")

	_, err = runValidate(t, dir, "--kyverno-policies", "--skip-kinds", "Namespace")
	require.NoError(t, err, "a skipped Namespace cannot surface a policy failure")
}

// teamNamespacePolicy enforces a `team` label on ConfigMaps, but only in
// Namespaces labelled tier=prod, so evaluating it needs the Namespace's labels.
const teamNamespacePolicy = `apiVersion: kyverno.io/v1
kind: ClusterPolicy
metadata:
  name: require-team-label-in-prod
spec:
  validationFailureAction: Enforce
  rules:
    - name: check-team
      match:
        any:
          - resources:
              kinds:
                - ConfigMap
              namespaceSelector:
                matchLabels:
                  tier: prod
      validate:
        message: "ConfigMaps in prod Namespaces must carry a team label"
        pattern:
          metadata:
            labels:
              team: "?*"
`

// namespaceDoc renders a Namespace named apps with the given tier label.
func namespaceDoc(tier string) string {
	return "apiVersion: v1\nkind: Namespace\nmetadata:\n  name: apps\n  labels:\n    tier: " + tier + "\n"
}

// writeLayeredTree writes a source tree with an `app` kustomization holding the
// policy and an unlabelled ConfigMap in Namespace apps, plus one kustomization per
// entry of namespaceLayers rendering Namespace apps with that tier. When
// ownTier is non-empty the app kustomization renders Namespace apps itself too.
func writeLayeredTree(t *testing.T, ownTier string, namespaceLayers ...string) string {
	t.Helper()

	root := t.TempDir()

	write := func(dir string, files map[string]string) {
		require.NoError(t, os.MkdirAll(dir, 0o750))

		for name, content := range files {
			require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600))
		}
	}

	appResources := "  - policy.yaml\n  - configmap.yaml\n"
	appFiles := map[string]string{
		"policy.yaml": teamNamespacePolicy,
		"configmap.yaml": "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: app-config\n" +
			"  namespace: apps\ndata:\n  key: value\n",
	}

	if ownTier != "" {
		appResources += "  - namespace.yaml\n"
		appFiles["namespace.yaml"] = namespaceDoc(ownTier)
	}

	appFiles["kustomization.yaml"] = "apiVersion: kustomize.config.k8s.io/v1beta1\n" +
		"kind: Kustomization\nresources:\n" + appResources
	write(filepath.Join(root, "app"), appFiles)

	for index, tier := range namespaceLayers {
		write(filepath.Join(root, "namespaces-"+string(rune('a'+index))), map[string]string{
			"kustomization.yaml": "apiVersion: kustomize.config.k8s.io/v1beta1\n" +
				"kind: Kustomization\nresources:\n  - namespace.yaml\n",
			"namespace.yaml": namespaceDoc(tier),
		})
	}

	return root
}

// A Namespace rendered by another kustomization supplies the labels a
// namespaceSelector needs, so the rule is evaluated and its enforced failure fails
// validation instead of being reported as not evaluable offline.
func TestValidateKyvernoUsesNamespaceFromAnotherKustomization(t *testing.T) {
	t.Parallel()

	_, err := runValidate(t, writeLayeredTree(t, "", "prod"), "--kyverno-policies")
	require.Error(t, err, "a Namespace from another kustomization must make the rule evaluable")
	require.ErrorContains(t, err, `policy "require-team-label-in-prod" rule "check-team" failed`)
	require.ErrorContains(t, err, "ConfigMap/apps/app-config")

	output, err := runValidate(t, writeLayeredTree(t, "", "dev"), "--kyverno-policies")
	require.NoError(t, err, "a Namespace outside the selector must not fail validation")
	assert.NotContains(t, output, "not evaluable offline")
}

// Two kustomizations rendering the same Namespace with different labels leave its
// labels unknown: the rule is reported as not evaluable, never guessed either way.
func TestValidateKyvernoConflictingNamespaceLabelsAreNotEvaluable(t *testing.T) {
	t.Parallel()

	output, err := runValidate(t, writeLayeredTree(t, "", "prod", "dev"), "--kyverno-policies")
	require.NoError(t, err, "conflicting Namespace labels must not produce an enforced failure")
	assert.Contains(
		t,
		output,
		`policy "require-team-label-in-prod" rule "check-team" not evaluable offline`,
	)
}

// Two kustomizations rendering the same Namespace with equal labels can still differ in
// an annotation that a mutation turns into a label. Whichever is applied last decides
// the label in the cluster, so it is unknown here.
func TestValidateKyvernoNamespacesMutatedDifferentlyAreNotEvaluable(t *testing.T) {
	t.Parallel()

	root := writeLayeredTree(t, "", "dev", "dev")

	require.NoError(t, os.WriteFile(filepath.Join(root, "app", "policy.yaml"), []byte(
		teamNamespacePolicy+`
---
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
          annotations: {promoted: "true"}
    mutate:
      patchStrategicMerge:
        metadata:
          labels:
            tier: prod
`), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(root, "namespaces-b", "namespace.yaml"), []byte(
		"apiVersion: v1\nkind: Namespace\nmetadata:\n  name: apps\n"+
			"  annotations:\n    promoted: \"true\"\n  labels:\n    tier: dev\n"), 0o600))

	output, err := runValidate(t, root, "--kyverno-policies")
	require.NoError(t, err, "disputed Namespace labels must not produce an enforced failure")
	assert.Contains(
		t,
		output,
		`policy "require-team-label-in-prod" rule "check-team" not evaluable offline`,
	)
}

// Two kustomizations each bring a policy that labels Namespaces, with different values.
// Every kustomization must see the label that the one rendering the Namespace ends up
// with, whatever the order of its own policies.
func TestValidateKyvernoSharesTheAdmittedNamespace(t *testing.T) {
	t.Parallel()

	setTier := func(tier string) string {
		return `apiVersion: kyverno.io/v1
kind: ClusterPolicy
metadata:
  name: tier-` + tier + `
spec:
  rules:
  - name: tier
    match:
      any:
      - resources:
          kinds: [Namespace]
    mutate:
      patchStrategicMerge:
        metadata:
          labels:
            tier: ` + tier + "\n"
	}

	results := map[string]bool{}

	for _, tiers := range [][]string{{"dev", "prod"}, {"prod", "dev"}} {
		root := writeLayeredTree(t, "", "staging")
		require.NoError(t, os.WriteFile(filepath.Join(root, "app", "policy.yaml"),
			[]byte(teamNamespacePolicy+"\n---\n"+setTier(tiers[0])), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(root, "namespaces-a", "namespace.yaml"),
			[]byte("apiVersion: v1\nkind: Namespace\nmetadata:\n  name: apps\n"+
				"  labels:\n    tier: staging\n---\n"+setTier(tiers[1])), 0o600))

		output, err := runValidate(t, root, "--kyverno-policies")
		assert.NotContains(t, output, "not evaluable offline")

		// The Namespace's own source applies its policy first, so the shared one decides.
		results[tiers[0]] = err != nil
	}

	assert.Equal(t, map[string]bool{"dev": false, "prod": true}, results)
}

// A MutatingPolicy is not applied offline. Whichever kustomization renders it, a rule that
// selects on a label it may write must be named, not skipped.
func TestValidateKyvernoNamesRuleBehindUnappliedNamespaceLabel(t *testing.T) {
	t.Parallel()

	const labelNamespaces = `apiVersion: policies.kyverno.io/v1
kind: MutatingPolicy
metadata:
  name: tier-namespaces
spec:
  matchConstraints:
    resourceRules:
    - apiGroups: [""]
      apiVersions: [v1]
      operations: [CREATE]
      resources: [namespaces]
  mutations:
  - patchType: ApplyConfiguration
    applyConfiguration:
      expression: 'Object{metadata: Object.metadata{labels: {"tier": "prod"}}}'
`

	for _, folder := range []string{"app", "namespaces-a"} {
		root := writeLayeredTree(t, "", "staging")

		content := teamNamespacePolicy
		file := "policy.yaml"

		if folder == "namespaces-a" {
			content = "apiVersion: v1\nkind: Namespace\nmetadata:\n  name: apps\n"
			file = "namespace.yaml"
		}

		require.NoError(t, os.WriteFile(
			filepath.Join(root, folder, file), []byte(content+"\n---\n"+labelNamespaces), 0o600,
		))

		output, err := runValidate(t, root, "--kyverno-policies")
		require.NoError(t, err)
		assert.Contains(t, output, `rule "check-team" not evaluable offline`, folder)
	}
}

// A kustomization's own Namespace wins over one rendered elsewhere, even when the
// others disagree among themselves.
func TestValidateKyvernoOwnNamespaceWins(t *testing.T) {
	t.Parallel()

	_, err := runValidate(t, writeLayeredTree(t, "prod", "dev", "staging"), "--kyverno-policies")
	require.Error(t, err, "the kustomization's own prod Namespace must be used")
	require.ErrorContains(t, err, `policy "require-team-label-in-prod" rule "check-team" failed`)

	_, err = runValidate(t, writeLayeredTree(t, "dev", "prod"), "--kyverno-policies")
	require.NoError(
		t,
		err,
		"the kustomization's own dev Namespace must win over another's prod one",
	)
}

// A kustomization that renders a valid Namespace but fails validation on another
// document still lends that Namespace to the others, so their rules stay evaluable
// rather than being reported as not evaluable offline.
func TestValidateKyvernoUsesNamespaceFromAFailedKustomization(t *testing.T) {
	t.Parallel()

	root := writeLayeredTree(t, "", "prod")
	layer := filepath.Join(root, "namespaces-a")
	require.NoError(t, os.WriteFile(filepath.Join(layer, "kustomization.yaml"), []byte(
		"apiVersion: kustomize.config.k8s.io/v1beta1\n"+
			"kind: Kustomization\nresources:\n  - namespace.yaml\n  - invalid.yaml\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(layer, "invalid.yaml"), []byte(
		"apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: invalid\n  namespace: apps\n"+
			"data: not-a-map\n"), 0o600))

	output, err := runValidate(t, root, "--kyverno-policies")
	require.Error(t, err, "the invalid document must still fail validation")
	require.ErrorContains(t, err, `policy "require-team-label-in-prod" rule "check-team" failed`)
	assert.NotContains(t, output, "not evaluable offline")
}

// A shared Namespace whose labels cannot be read leaves them unknown: the rule is
// reported as not evaluable instead of treating the Namespace as unlabelled.
func TestValidateKyvernoMalformedSharedNamespaceLabelsAreNotEvaluable(t *testing.T) {
	t.Parallel()

	root := writeLayeredTree(t, "", "prod")
	require.NoError(t, os.WriteFile(filepath.Join(root, "namespaces-a", "namespace.yaml"), []byte(
		"apiVersion: v1\nkind: Namespace\nmetadata:\n  name: apps\n  labels:\n    tier: 1\n",
	), 0o600))

	output, _ := runValidate(t, root, "--kyverno-policies")
	assert.Contains(
		t,
		output,
		`policy "require-team-label-in-prod" rule "check-team" not evaluable offline`,
	)
}

// requireTeamLabelValidatingPolicy is the CEL ValidatingPolicy form of
// requireTeamLabelPolicy, with the given validation action.
func requireTeamLabelValidatingPolicy(action string) string {
	return `apiVersion: policies.kyverno.io/v1
kind: ValidatingPolicy
metadata:
  name: require-team-label-cel
spec:
  validationActions: [` + action + `]
  matchConstraints:
    resourceRules:
      - apiGroups: [""]
        apiVersions: ["v1"]
        operations: ["CREATE", "UPDATE"]
        resources: ["configmaps"]
  validations:
    - expression: "has(object.metadata.labels) && 'team' in object.metadata.labels"
      message: "ConfigMaps must carry a team label"
`
}

func TestValidateKyvernoValidatingPolicyOffByDefault(t *testing.T) {
	t.Parallel()

	dir := writeKyvernoKustomization(t, requireTeamLabelValidatingPolicy("Deny"), false)

	out, err := runValidate(t, dir)
	require.NoError(t, err, "without --kyverno-policies the policy must not be evaluated")
	assert.NotContains(t, out, "require-team-label-cel")
}

func TestValidateKyvernoValidatingPolicyDenyViolationFails(t *testing.T) {
	t.Parallel()

	dir := writeKyvernoKustomization(t, requireTeamLabelValidatingPolicy("Deny"), false)

	_, err := runValidate(t, dir, "--kyverno-policies")
	require.Error(t, err, "a denying ValidatingPolicy failure must fail validation")
	require.ErrorContains(t, err, "kyverno policy violation")
	require.ErrorContains(t, err, `policy "require-team-label-cel" failed`)
	require.ErrorContains(t, err, "ConfigMap/default/app-config", "the failure names the resource")
	require.ErrorContains(t, err, "ConfigMaps must carry a team label", "the message surfaces")
}

func TestValidateKyvernoValidatingPolicyAuditViolationWarns(t *testing.T) {
	t.Parallel()

	dir := writeKyvernoKustomization(t, requireTeamLabelValidatingPolicy("Audit"), false)

	out, err := runValidate(t, dir, "--kyverno-policies")
	require.NoError(t, err, "an audit-only failure must not fail validation")
	assert.Contains(t, out, "Kyverno policy warning", "the audit failure is reported")
	assert.Contains(t, out, `policy "require-team-label-cel" failed (audit)`)
}

func TestValidateKyvernoValidatingPolicySatisfiedPasses(t *testing.T) {
	t.Parallel()

	dir := writeKyvernoKustomization(t, requireTeamLabelValidatingPolicy("Deny"), true)

	out, err := runValidate(t, dir, "--kyverno-policies")
	require.NoError(t, err, "a document satisfying the policy passes")
	assert.NotContains(t, out, "Kyverno policy warning")
}
