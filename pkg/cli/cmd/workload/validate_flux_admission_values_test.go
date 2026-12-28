package workload_test

import (
	"strings"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/cli/cmd/workload"
	"github.com/stretchr/testify/require"
)

func admissionValueTree(defaultValue string) map[string]string {
	return map[string]string{
		"clusters/prod/kustomization.yaml": kustomizationOf(
			"policy.yaml",
			"apps.yaml",
			"variables.yaml",
		),
		"clusters/prod/policy.yaml": requireReplicasPolicy,
		"clusters/prod/apps.yaml": fluxKustomization(
			"apps", "flux-system", "./apps", variablesFrom("ConfigMap"),
		),
		"clusters/prod/variables.yaml": variablesSource("ConfigMap", "data:\n  replicas: '2'\n"),
		"apps/kustomization.yaml":      kustomizationOf("helmrelease.yaml"),
		"apps/helmrelease.yaml":        podinfoRelease + "    replicaCount: ${replicas:=" + defaultValue + "}\n",
	}
}

func TestValidateFluxAdmissionUsesConfigMapValue(t *testing.T) {
	t.Parallel()

	files := admissionValueTree("1")
	_, err := runBindingValidate(t, writeTree(t, files))
	require.NoError(t, err, "the cluster's two replicas satisfy the policy")

	files = admissionValueTree("2")
	files["clusters/prod/variables.yaml"] = variablesSource("ConfigMap", "data:\n  replicas: '1'\n")
	_, err = runBindingValidate(t, writeTree(t, files))
	require.ErrorIs(
		t,
		err,
		workload.ErrKyvernoPolicyViolation,
		"the unsafe cluster value must be reported",
	)
	require.ErrorContains(t, err, "clusters/prod")
}

func TestValidateFluxAdmissionShowsClusterAndDeduplicates(t *testing.T) {
	t.Parallel()

	files := admissionValueTree("2")
	for _, cluster := range []string{"east", "west"} {
		files["clusters/"+cluster+"/kustomization.yaml"] = kustomizationOf(
			"variables.yaml",
			"apps.yaml",
		)
		files["clusters/"+cluster+"/apps.yaml"] = files["clusters/prod/apps.yaml"]
		files["clusters/"+cluster+"/variables.yaml"] = variablesSource(
			"ConfigMap",
			"data:\n  replicas: '1'\n",
		)
	}

	_, err := runBindingValidate(t, writeTree(t, files))
	require.ErrorIs(t, err, workload.ErrKyvernoPolicyViolation)
	require.ErrorContains(t, err, "clusters/east")
	require.ErrorContains(t, err, "clusters/west")
	require.NotContains(t, err.Error(), "clusters/prod")
	require.Equal(t, 1, strings.Count(err.Error(), "HelmReleases must run at least two replicas"))
}

func TestValidateFluxAdmissionInlineValueOverridesSources(t *testing.T) {
	t.Parallel()

	files := admissionValueTree("1")
	files["clusters/prod/variables.yaml"] = variablesSource("ConfigMap", "data:\n  replicas: '1'\n")
	files["clusters/prod/apps.yaml"] += "    substitute:\n      replicas: '2'\n"
	_, err := runBindingValidate(t, writeTree(t, files))
	require.NoError(t, err)
}

func TestValidateFluxAdmissionUnreadableSecretKeepsFallback(t *testing.T) {
	t.Parallel()

	files := admissionValueTree("2")
	files["clusters/prod/apps.yaml"] = fluxKustomization(
		"apps",
		"flux-system",
		"./apps",
		variablesFrom("Secret"),
	)
	files["clusters/prod/variables.yaml"] = variablesSource(
		"Secret",
		"stringData:\n  replicas: ENC[fixture]\n",
	)
	_, err := runBindingValidate(t, writeTree(t, files))
	require.NoError(t, err)
}

func TestValidateFluxAdmissionKeepsBareSecretPlaceholderWithInlineValue(t *testing.T) {
	t.Parallel()

	const (
		policy = `apiVersion: kyverno.io/v1
kind: ClusterPolicy
metadata:
  name: require-token
spec:
  validationFailureAction: Enforce
  rules:
    - name: config-needs-token
      match:
        any:
          - resources:
              kinds:
                - ConfigMap
      validate:
        message: "Configuration must have a nonempty token"
        pattern:
          data:
            token: "?*"
            region: "eu"
            fallback: "offline"
`
		config = `apiVersion: v1
kind: ConfigMap
metadata:
  name: settings
data:
  token: '${token}'
  region: '${region:=us}'
  fallback: '${token:=offline}'
`
	)

	files := map[string]string{
		"clusters/prod/kustomization.yaml": kustomizationOf(
			"apps.yaml",
			"policy.yaml",
			"variables.yaml",
		),
		"clusters/prod/apps.yaml": fluxKustomization(
			"apps", "flux-system", "./apps", variablesFrom("Secret"),
		) + "    substitute:\n      region: eu\n",
		"clusters/prod/policy.yaml": policy,
		"clusters/prod/variables.yaml": variablesSource(
			"Secret", "stringData:\n  token: ENC[fixture]\n",
		),
		"apps/kustomization.yaml": kustomizationOf("settings.yaml"),
		"apps/settings.yaml":      config,
	}

	_, err := runBindingValidate(t, writeTree(t, files))
	require.NoError(t, err, "known region and fallback coexist with the offline token placeholder")
}

const requireProductionSettingsPolicy = `apiVersion: kyverno.io/v1
kind: ClusterPolicy
metadata:
  name: require-production-settings
spec:
  validationFailureAction: Enforce
  rules:
    - name: use-production
      match:
        any:
          - resources:
              kinds:
                - ConfigMap
              names:
                - settings
      validate:
        message: "Production settings must use the production environment"
        pattern:
          data:
            environment: production
`

const environmentSettingsConfig = `apiVersion: v1
kind: ConfigMap
metadata:
  name: settings
data:
  environment: '${environment:=production}'
`

func TestValidateFluxAdmissionUsesParentOutput(t *testing.T) {
	t.Parallel()

	for _, source := range []string{"ConfigMap", "child Kustomization"} {
		t.Run(source, func(t *testing.T) {
			t.Parallel()

			files := map[string]string{
				"clusters/prod/kustomization.yaml": kustomizationOf("policy.yaml", "parent.yaml"),
				"clusters/prod/policy.yaml":        requireProductionSettingsPolicy,
				"clusters/prod/parent.yaml": fluxKustomization(
					"parent",
					"flux-system",
					"./settings",
					"  postBuild:\n    substitute:\n      STAGE: staging\n",
				),
				"settings/apps.yaml": fluxKustomization(
					"apps", "flux-system", "./apps", variablesFrom("ConfigMap"),
				),
				"settings/kustomization.yaml": kustomizationOf("apps.yaml", "variables.yaml"),
				"settings/variables.yaml": variablesSource(
					"ConfigMap", "data:\n  environment: '${STAGE:=production}'\n",
				),
				"apps/kustomization.yaml": kustomizationOf("settings.yaml"),
				"apps/settings.yaml":      environmentSettingsConfig,
			}
			if source == "child Kustomization" {
				files["settings/apps.yaml"] = fluxKustomization(
					"apps", "flux-system", "./apps",
					"  postBuild:\n    substitute:\n      environment: '${STAGE:=production}'\n",
				)
			}

			_, err := runBindingValidate(t, writeTree(t, files))
			require.ErrorIs(t, err, workload.ErrKyvernoPolicyViolation)
			require.ErrorContains(t, err, "clusters/prod")
		})
	}
}
