package workload_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// floatingTagsException is a PolicyException from the no-floating-tags policy
// for the documents that expression selects.
func floatingTagsException(expression string) string {
	return `apiVersion: policies.kyverno.io/v1
kind: PolicyException
metadata:
  name: allow-floating-tags
  namespace: kyverno
spec:
  policyRefs:
    - name: no-floating-tags
      kind: ValidatingPolicy
  matchConditions:
    - name: selected
      expression: "` + expression + `"
`
}

const (
	classicConfigMapException = `apiVersion: kyverno.io/v2
kind: PolicyException
metadata:
  name: allow-unlabelled-config
  namespace: kyverno
spec:
  exceptions:
    - policyName: require-team-label
      ruleNames: [check-team]
  match:
    any:
      - resources:
          kinds: [ConfigMap]
          namespaces: [apps]
          names: [app-config]
`
	classicExceptionWarning = `policy "kyverno/allow-unlabelled-config" not evaluable offline`
)

func TestValidateKyvernoClassicException(t *testing.T) {
	t.Parallel()

	t.Run("exception only", func(t *testing.T) {
		t.Parallel()

		root := writeTwoLayerTree(t,
			map[string]string{"exception.yaml": classicConfigMapException},
			map[string]string{"configmap.yaml": unlabelledConfigMap},
		)

		out, err := validateKyvernoPolicies(t, root)
		require.NoError(t, err)
		assert.NotContains(t, out, classicExceptionWarning)
		assert.NotContains(t, out, "exempt by")
	})

	t.Run("enforcing policy", func(t *testing.T) {
		t.Parallel()

		root := writeTwoLayerTree(t,
			map[string]string{
				"exception.yaml": classicConfigMapException,
				"policy.yaml":    requireTeamLabelPolicy("Enforce"),
			},
			map[string]string{"configmap.yaml": unlabelledConfigMap},
		)

		out, err := validateKyvernoPolicies(t, root)
		require.NoError(t, err)
		assert.Contains(
			t,
			out,
			`policy "require-team-label" rule "check-team" not applied, exempt by `+
				`PolicyException kyverno/allow-unlabelled-config: ConfigMap/apps/app-config`,
		)
	})
}

func TestValidateKyvernoClassicExceptionDoesNotExempt(t *testing.T) {
	t.Parallel()

	t.Run("unmatched resource", func(t *testing.T) {
		t.Parallel()

		root := writeTwoLayerTree(
			t,
			map[string]string{
				"exception.yaml": classicConfigMapException,
				"policy.yaml":    requireTeamLabelPolicy("Enforce"),
			},
			map[string]string{
				"configmap.yaml": strings.Replace(
					unlabelledConfigMap,
					"app-config",
					"another-config",
					1,
				),
			},
		)

		out, err := validateKyvernoPolicies(t, root)
		require.ErrorContains(t, err, `policy "require-team-label" rule "check-team" failed`)
		assert.NotContains(t, out, "exempt by")
	})

	t.Run("unavailable operation filter", func(t *testing.T) {
		t.Parallel()

		root := writeTwoLayerTree(t,
			map[string]string{
				"exception.yaml": classicConfigMapException + "          operations: [UPDATE]\n",
				"policy.yaml":    requireTeamLabelPolicy("Enforce"),
			},
			map[string]string{"configmap.yaml": unlabelledConfigMap},
		)

		out, err := validateKyvernoPolicies(t, root)
		require.ErrorContains(t, err, `policy "require-team-label" rule "check-team" failed`)
		assert.Contains(t, out, classicExceptionWarning)
		assert.NotContains(t, out, "exempt by")
	})
}

func TestValidateKyvernoClassicExceptionForMutation(t *testing.T) {
	t.Parallel()

	mutationException := strings.NewReplacer(
		"require-team-label", "add-team-label",
		"check-team", "add-team",
	).Replace(classicConfigMapException)

	root := writeTwoLayerTree(t,
		map[string]string{
			"exception.yaml":  mutationException,
			"mutation.yaml":   configMapTeamMutation,
			"validation.yaml": requireTeamLabelPolicy("Enforce"),
		},
		map[string]string{"configmap.yaml": unlabelledConfigMap},
	)

	out, err := validateKyvernoPolicies(t, root)
	require.ErrorContains(t, err, `policy "require-team-label" rule "check-team" failed`)
	assert.Contains(
		t,
		out,
		`policy "add-team-label" rule "add-team" not applied, exempt by PolicyException`,
	)
}

func TestValidateKyvernoMalformedClassicExceptionFails(t *testing.T) {
	t.Parallel()

	const exception = `apiVersion: kyverno.io/v2
kind: PolicyException
metadata:
  name: allow-unlabelled-config
  namespace: kyverno
spec:
  match:
    any:
      - resources:
          kinds: [ConfigMap]
`

	for _, testCase := range []struct {
		name        string
		rule        string
		errorDetail string
	}{
		{
			name:        "misspelled field",
			rule:        "    - policyNmae: require-team-label\n      ruleNames: [check-team]\n",
			errorDetail: "policyNmae",
		},
		{
			name:        "missing policy name",
			rule:        "    - ruleNames: [check-team]\n",
			errorDetail: "spec.exceptions[0].policyName",
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			root := writeTwoLayerTree(t,
				map[string]string{"exception.yaml": exception + "  exceptions:\n" + testCase.rule},
				map[string]string{"configmap.yaml": unlabelledConfigMap},
			)

			out, err := validateKyvernoPolicies(t, root)
			require.ErrorContains(t, err, "load classic Kyverno PolicyException")
			require.ErrorContains(t, err, "allow-unlabelled-config")
			require.ErrorContains(t, err, testCase.errorDetail)
			assert.NotContains(t, out, "exempt by")
		})
	}
}

// An exception that the infrastructure layer renders next to its policy exempts
// the Deployment of the apps layer, and the output says so
// (devantler-tech/ksail#9378).
func TestValidateKyvernoExceptionFromAnotherKustomizationExempts(t *testing.T) {
	t.Parallel()

	for _, action := range []string{"Deny", "Audit"} {
		root := writeTwoLayerTree(t,
			map[string]string{
				"policy.yaml":    noFloatingTagsPolicy(action),
				"exception.yaml": floatingTagsException("object.metadata.name == 'web'"),
			},
			map[string]string{"deployment.yaml": floatingDeployment("nginx:latest")},
		)

		out, err := validateKyvernoPolicies(t, root)
		require.NoError(t, err, action)
		assert.NotContains(t, out, "Kyverno policy warning", action)
		assert.Contains(t, out, `Kyverno policy "no-floating-tags" not applied, exempt by `+
			`PolicyException kyverno/allow-floating-tags: Deployment/apps/web`, action)
	}
}

// An exception that selects another object leaves the violation blocking.
func TestValidateKyvernoExceptionForAnotherObjectFails(t *testing.T) {
	t.Parallel()

	root := writeTwoLayerTree(t,
		map[string]string{
			"policy.yaml":    noFloatingTagsPolicy("Deny"),
			"exception.yaml": floatingTagsException("object.metadata.name == 'other'"),
		},
		map[string]string{"deployment.yaml": floatingDeployment("nginx:latest")},
	)

	out, err := validateKyvernoPolicies(t, root)
	require.ErrorContains(t, err, `policy "no-floating-tags" failed for Deployment/apps/web`)
	assert.NotContains(t, out, "exempt by")
}

// An exception that depends on the requester, which nothing in this tree names,
// neither exempts nor is ignored: the failure is a warning that names it.
func TestValidateKyvernoUndecidableExceptionWarns(t *testing.T) {
	t.Parallel()

	root := writeTwoLayerTree(t,
		map[string]string{
			"policy.yaml":    noFloatingTagsPolicy("Deny"),
			"exception.yaml": floatingTagsException("request.userInfo.username == 'admin'"),
		},
		map[string]string{"deployment.yaml": floatingDeployment("nginx:latest")},
	)

	out, err := validateKyvernoPolicies(t, root)
	require.NoError(t, err)
	assert.Contains(
		t,
		out,
		`policy "no-floating-tags" not evaluable offline for Deployment/apps/web`,
	)
	assert.Contains(t, out, "PolicyException kyverno/allow-floating-tags may exempt it")
	assert.NotContains(t, out, "exempt by")
}

// A kustomization's own copy of an exception is the one that applies to it.
func TestValidateKyvernoOwnExceptionWinsOverASharedOne(t *testing.T) {
	t.Parallel()

	root := writeTwoLayerTree(t,
		map[string]string{
			"policy.yaml":    noFloatingTagsPolicy("Deny"),
			"exception.yaml": floatingTagsException("object.metadata.name == 'web'"),
		},
		map[string]string{
			"deployment.yaml": floatingDeployment("nginx:latest"),
			"exception.yaml":  floatingTagsException("object.metadata.name == 'other'"),
		},
	)

	_, err := validateKyvernoPolicies(t, root)
	require.ErrorContains(t, err, `policy "no-floating-tags" failed for Deployment/apps/web`)
}

// An exception that does not decode is an error, as a policy is: leaving it out
// would report failures that a cluster accepts.
func TestValidateKyvernoMalformedExceptionFails(t *testing.T) {
	t.Parallel()

	root := writeTwoLayerTree(t,
		map[string]string{
			"policy.yaml": noFloatingTagsPolicy("Deny"),
			"exception.yaml": `apiVersion: policies.kyverno.io/v1
kind: PolicyException
metadata:
  name: allow-floating-tags
spec:
  policyRefs: no-floating-tags
`,
		},
		map[string]string{"deployment.yaml": floatingDeployment("nginx:1.27.0")},
	)

	_, err := validateKyvernoPolicies(t, root)
	require.ErrorContains(t, err, "load Kyverno PolicyException")
}
