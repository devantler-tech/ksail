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

// Flux decrypts the value first, so its committed text must not reach a policy.
// A key SOPS left readable is still the value the cluster uses.
func TestValidateFluxAdmissionKeepsFallbackForEncryptedConfigMapValue(t *testing.T) {
	t.Parallel()

	const encrypted = "  other: ENC[AES256_GCM,data:Zg==,type:str]\nsops:\n  mac: fixture\n"

	files := admissionValueTree("2")
	files["clusters/prod/variables.yaml"] = variablesSource(
		"ConfigMap",
		"data:\n  replicas: ENC[AES256_GCM,data:Zg==,type:str]\n"+encrypted,
	)
	_, err := runBindingValidate(t, writeTree(t, files))
	require.NoError(t, err, "an encrypted value is unknown, so the default applies")

	files["clusters/prod/variables.yaml"] = variablesSource(
		"ConfigMap",
		"data:\n  replicas: '1'\n"+encrypted,
	)
	_, err = runBindingValidate(t, writeTree(t, files))
	require.ErrorIs(t, err, workload.ErrKyvernoPolicyViolation)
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

func stageSubstitution(stage string) string {
	return "  postBuild:\n    substitute:\n      STAGE: " + stage + "\n"
}

func forwardedAdmissionTree(
	parentPostBuild, fallback string,
	throughIntermediate bool,
) (map[string]string, string, string) {
	files := map[string]string{
		"clusters/prod/kustomization.yaml": kustomizationOf("policy.yaml", "parent.yaml"),
		"clusters/prod/policy.yaml":        requireProductionSettingsPolicy,
		"clusters/prod/parent.yaml": fluxKustomization(
			"parent", "flux-system", "./settings", parentPostBuild,
		),
		"apps/kustomization.yaml": kustomizationOf("settings.yaml"),
		"apps/settings.yaml": strings.Replace(
			environmentSettingsConfig,
			"${environment:=production}",
			"${environment:="+fallback+"}",
			1,
		),
	}

	childDir, childStage := "settings", "STAGE"

	if throughIntermediate {
		files["settings/kustomization.yaml"] = kustomizationOf("intermediate.yaml")
		files["settings/intermediate.yaml"] = fluxKustomization(
			"intermediate", "flux-system", "./nested",
			"  postBuild:\n    substitute:\n      FORWARDED_STAGE: '${STAGE}'\n",
		)
		childDir, childStage = "nested", "FORWARDED_STAGE"
	}

	return files, childDir, childStage
}

func forwardedInlineAdmissionTree(
	parentPostBuild, fallback string,
	throughIntermediate bool,
) map[string]string {
	files, childDir, childStage := forwardedAdmissionTree(
		parentPostBuild,
		fallback,
		throughIntermediate,
	)
	files[childDir+"/kustomization.yaml"] = kustomizationOf("apps.yaml")
	files[childDir+"/apps.yaml"] = fluxKustomization(
		"apps", "flux-system", "./apps",
		"  postBuild:\n    substitute:\n      environment: '${"+childStage+"}'\n",
	)

	return files
}

func forwardedConfigMapAdmissionTree(
	parentPostBuild, fallback string,
	throughIntermediate bool,
) map[string]string {
	files, childDir, childStage := forwardedAdmissionTree(
		parentPostBuild,
		fallback,
		throughIntermediate,
	)
	files[childDir+"/kustomization.yaml"] = kustomizationOf("apps.yaml", "variables.yaml")
	files[childDir+"/apps.yaml"] = fluxKustomization(
		"apps", "flux-system", "./apps", variablesFrom("ConfigMap"),
	)
	files[childDir+"/variables.yaml"] = variablesSource(
		"ConfigMap", "data:\n  environment: '${"+childStage+"}'\n",
	)

	return files
}

func TestValidateFluxAdmissionUsesForwardedInlineValue(t *testing.T) {
	t.Parallel()

	checkForwardedAdmissionValue(t, forwardedInlineAdmissionTree)
}

func TestValidateFluxAdmissionUsesForwardedConfigMapValue(t *testing.T) {
	t.Parallel()

	checkForwardedAdmissionValue(t, forwardedConfigMapAdmissionTree)
}

func checkForwardedAdmissionValue(
	t *testing.T,
	buildTree func(parentPostBuild, fallback string, throughIntermediate bool) map[string]string,
) {
	t.Helper()

	for name, throughIntermediate := range map[string]bool{"one parent": false, "two parents": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			// The manifest defaults give the opposite admission result from the supplied values.
			files := buildTree(stageSubstitution("production"), "staging", throughIntermediate)
			_, err := runBindingValidate(t, writeTree(t, files))
			require.NoError(t, err, "the parent supplies production")

			files = buildTree(stageSubstitution("staging"), "production", throughIntermediate)
			_, err = runBindingValidate(t, writeTree(t, files))
			require.ErrorIs(t, err, workload.ErrKyvernoPolicyViolation)
			require.ErrorContains(t, err, "Production settings must use the production environment")
			require.ErrorContains(t, err, "clusters/prod")
		})
	}
}

func TestValidateFluxAdmissionKeepsFallbackForUnresolvedConfigMapForwarding(t *testing.T) {
	t.Parallel()

	parentPostBuild := strings.Replace(
		variablesFrom("ConfigMap"),
		"name: variables",
		"name: parent-values",
		1,
	) +
		"    substitute:\n      PREFIX: stag\n"

	for name, data := range map[string]string{
		"missing source":  "",
		"encrypted value": "data:\n  SUFFIX: ENC[AES256_GCM,data:Zg==,type:str]\nsops:\n  mac: fixture\n",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			files := forwardedConfigMapAdmissionTree(parentPostBuild, "production", false)
			// Expanding the unknown suffix's template default would produce staging.
			files["settings/variables.yaml"] = variablesSource(
				"ConfigMap", "data:\n  environment: '${PREFIX}${SUFFIX:=ing}'\n",
			)

			if data != "" {
				files["clusters/prod/kustomization.yaml"] = kustomizationOf(
					"policy.yaml", "parent.yaml", "parent-values.yaml",
				)
				files["clusters/prod/parent-values.yaml"] = strings.Replace(
					variablesSource("ConfigMap", data), "name: variables", "name: parent-values", 1,
				)
			}

			_, err := runBindingValidate(t, writeTree(t, files))
			require.NoError(
				t,
				err,
				"an unknown suffix keeps the entire value at the workload default",
			)
		})
	}
}

func TestValidateFluxAdmissionUsesLiteralFromOptedOutConfigMap(t *testing.T) {
	t.Parallel()

	files := forwardedConfigMapAdmissionTree(stageSubstitution("production"), "production", false)
	files["settings/variables.yaml"] = strings.Replace(
		files["settings/variables.yaml"], "metadata:\n", substitutionDisabledMetadata, 1,
	)
	files["clusters/prod/policy.yaml"] = strings.NewReplacer(
		"metadata:\n",
		substitutionDisabledMetadata,
		"Production settings must use the production environment",
		"Settings must preserve the literal template",
		"environment: production",
		"environment: '${STAGE}'",
	).Replace(requireProductionSettingsPolicy)

	_, err := runBindingValidate(t, writeTree(t, files))
	require.NoError(t, err, "the child reads the literal template from the opted-out source")
}

const substitutionDisabledMetadata = "metadata:\n  annotations:\n    kustomize.toolkit.fluxcd.io/substitute: disabled\n"

func TestValidateFluxAdmissionKeepsFallbackForUnresolvedInlineForwarding(t *testing.T) {
	t.Parallel()

	files := forwardedInlineAdmissionTree(
		variablesFrom("Secret")+"    substitute:\n      OTHER: harmless\n", "production", true,
	)
	files["clusters/prod/kustomization.yaml"] = kustomizationOf(
		"policy.yaml",
		"parent.yaml",
		"variables.yaml",
	)
	files["clusters/prod/variables.yaml"] = variablesSource(
		"Secret", "stringData:\n  STAGE: ENC[fixture]\n",
	)

	_, err := runBindingValidate(t, writeTree(t, files))
	require.NoError(t, err, "an unreadable source stays unknown through both parents")
}

func TestValidateFluxAdmissionKeepsFallbackForOptedOutChild(t *testing.T) {
	t.Parallel()

	files := forwardedInlineAdmissionTree(stageSubstitution("staging"), "production", false)
	files["settings/apps.yaml"] = strings.Replace(
		files["settings/apps.yaml"],
		"metadata:\n",
		substitutionDisabledMetadata,
		1,
	)

	_, err := runBindingValidate(t, writeTree(t, files))
	require.NoError(t, err, "the parent does not substitute into the opted-out child")
}

func TestValidateFluxAdmissionKeepsFallbackForAmbiguousInlineForwarding(t *testing.T) {
	t.Parallel()

	files := forwardedInlineAdmissionTree(stageSubstitution("staging"), "production", false)
	files["clusters/prod/kustomization.yaml"] = kustomizationOf(
		"policy.yaml",
		"parent.yaml",
		"second.yaml",
	)
	files["clusters/prod/second.yaml"] = fluxKustomization(
		"second", "flux-system", "./settings", stageSubstitution("preview"),
	)

	_, err := runBindingValidate(t, writeTree(t, files))
	require.NoError(t, err, "disagreeing active parents leave the forwarded value unknown")

	files["clusters/prod/second.yaml"] += "  suspend: true\n"
	_, err = runBindingValidate(t, writeTree(t, files))
	require.ErrorIs(
		t,
		err,
		workload.ErrKyvernoPolicyViolation,
		"the only active parent supplies staging",
	)
}

func TestValidateFluxAdmissionIgnoresPossiblyMutatedSourceValues(t *testing.T) {
	t.Parallel()

	const mutation = `apiVersion: kyverno.io/v1
kind: ClusterPolicy
metadata:
  name: set-production-replicas
spec:
  rules:
    - name: set-replicas
      match:
        any:
          - resources:
              kinds:
                - ConfigMap
              names:
                - variables
      mutate:
        patchStrategicMerge:
          data:
            replicas: "2"
`

	files := admissionValueTree("2")
	files["clusters/prod/kustomization.yaml"] = kustomizationOf(
		"policy.yaml", "apps.yaml", "variables.yaml", "mutation.yaml",
	)
	files["clusters/prod/variables.yaml"] = variablesSource("ConfigMap", "data:\n  replicas: '1'\n")
	files["clusters/prod/mutation.yaml"] = mutation

	_, err := runBindingValidate(t, writeTree(t, files))
	require.NoError(t, err, "pre-admission ConfigMap data cannot override the offline fallback")

	files["clusters/prod/mutation.yaml"] = strings.ReplaceAll(mutation, "variables", "other")
	_, err = runBindingValidate(t, writeTree(t, files))
	require.ErrorIs(t, err, workload.ErrKyvernoPolicyViolation)
}

//nolint:paralleltest // The schema helper isolates process-wide cache paths.
func TestValidateFluxAdmissionUsesSelectedSchemaWithoutHelm(t *testing.T) {
	seedSuppliedTypesCache(t)
	location := suppliedTypesLocation(t, "local")

	const policy = `apiVersion: kyverno.io/v1
kind: ClusterPolicy
metadata:
  name: require-typed-placeholder
spec:
  validationFailureAction: Enforce
  rules:
    - name: check-size
      match:
        any:
          - resources:
              kinds:
                - SuppliedTypes
      validate:
        message: "The size placeholder must be zero"
        pattern:
          spec:
            size: 0
`

	manifest := strings.Replace(
		typedLocationManifest,
		"\nspec:\n",
		"\n  annotations:\n    region: '${region:=us}'\nspec:\n",
		1,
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
			"Secret", "stringData:\n  SIZE: ENC[fixture]\n  ENABLED: ENC[fixture]\n",
		),
		"apps/kustomization.yaml": kustomizationOf("widget.yaml"),
		"apps/widget.yaml":        manifest,
	}

	_, err := runValidate(t, writeTree(t, files), "--kyverno-policies", "--skip-helm-render",
		"--strict", "--schema-location-mode", "only", "--schema-location", location)
	require.NoError(t, err, "the selected schema types the placeholder used during admission")
}

func TestValidateFluxAdmissionKeepsHelmRenderedChildren(t *testing.T) {
	t.Parallel()

	chart := writeTree(t, map[string]string{
		"Chart.yaml":          "apiVersion: v2\nname: bindings\nversion: 0.1.0\n",
		"templates/apps.yaml": fluxKustomization("apps", "flux-system", "./apps", ""),
	})

	const (
		release = `apiVersion: helm.toolkit.fluxcd.io/v2
kind: HelmRelease
metadata:
  name: bindings
  namespace: flux-system
  annotations:
    region: '${region:=us}'
spec:
  interval: 5m
  chartRef:
    kind: OCIRepository
    name: bindings
`
		repository = `apiVersion: source.toolkit.fluxcd.io/v1
kind: OCIRepository
metadata:
  name: bindings
  namespace: flux-system
spec:
  interval: 5m
  url: `
	)

	files := map[string]string{
		"clusters/prod/kustomization.yaml": kustomizationOf("parent.yaml", "policy.yaml"),
		"clusters/prod/parent.yaml": fluxKustomization(
			"parent",
			"flux-system",
			"./parent",
			"  postBuild:\n    substitute:\n      region: eu\n",
		),
		"clusters/prod/policy.yaml": requireProductionSettingsPolicy,
		"parent/kustomization.yaml": kustomizationOf("helmrelease.yaml", "ocirepository.yaml"),
		"parent/helmrelease.yaml":   release,
		"parent/ocirepository.yaml": repository + chart + "\n",
		"apps/kustomization.yaml":   kustomizationOf("settings.yaml"),
		"apps/settings.yaml":        environmentSettingsConfig,
	}

	_, err := runValidate(t, writeTree(t, files), "--kyverno-policies",
		"--schema-location-mode", "only", "--schema-location", t.TempDir())
	require.NoError(t, err, "substitution in the HelmRelease preserves the rendered Flux child")
}

func TestValidateFluxAdmissionUsesClusterPoliciesForUnchangedWorkload(t *testing.T) {
	t.Parallel()

	files := map[string]string{
		"clusters/prod/kustomization.yaml": kustomizationOf("apps.yaml", "policies.yaml"),
		"clusters/prod/apps.yaml": fluxKustomization(
			"apps", "flux-system", "./apps", "",
		),
		"clusters/prod/policies.yaml": fluxKustomization(
			"policies",
			"flux-system",
			"./policies",
			"  postBuild:\n    substitute:\n      MIN: '2'\n",
		),
		"policies/kustomization.yaml": kustomizationOf("policy.yaml"),
		"policies/policy.yaml": strings.Replace(
			requireReplicasPolicy,
			">=2",
			">=${MIN:=1}",
			1,
		),
		"apps/kustomization.yaml": kustomizationOf("helmrelease.yaml"),
		"apps/helmrelease.yaml":   podinfoRelease + "    replicaCount: 1\n",
	}

	_, err := runBindingValidate(t, writeTree(t, files))
	require.ErrorIs(t, err, workload.ErrKyvernoPolicyViolation)
	require.ErrorContains(t, err, "clusters/prod")
}

func TestValidateFluxAdmissionKeepsFallbackForUnknownChildValue(t *testing.T) {
	t.Parallel()

	for name, inline := range map[string]string{
		"with a known value":    "    substitute:\n      STAGE: production\n",
		"without a known value": "",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			files := admissionValueTree("2")
			files["clusters/prod/apps.yaml"] = fluxKustomization(
				"parent", "flux-system", "./settings", variablesFrom("Secret"),
			) + inline
			files["clusters/prod/variables.yaml"] = variablesSource(
				"Secret", "stringData:\n  COUNT: ENC[fixture]\n",
			)
			files["settings/kustomization.yaml"] = kustomizationOf("apps.yaml")
			files["settings/apps.yaml"] = fluxKustomization(
				"apps",
				"flux-system",
				"./apps",
				"  postBuild:\n    substitute:\n      replicas: '${COUNT}'\n",
			)

			_, err := runBindingValidate(t, writeTree(t, files))
			require.NoError(t, err, "an unresolved parent value must not suppress the fallback")
		})
	}
}

// A policy may change the values a Kustomization holds before Flux reads them.
func TestValidateFluxAdmissionIgnoresPossiblyMutatedInlineValues(t *testing.T) {
	t.Parallel()

	const mutation = `apiVersion: kyverno.io/v1
kind: ClusterPolicy
metadata:
  name: set-production-replicas
spec:
  rules:
    - name: set-replicas
      match:
        any:
          - resources:
              kinds:
                - Kustomization
              names:
                - apps
      mutate:
        patchStrategicMerge:
          spec:
            postBuild:
              substitute:
                replicas: "2"
`

	files := admissionValueTree("2")
	files["clusters/prod/kustomization.yaml"] = kustomizationOf(
		"policy.yaml", "apps.yaml", "variables.yaml", "mutation.yaml",
	)
	files["clusters/prod/apps.yaml"] += "    substitute:\n      replicas: '1'\n"
	files["clusters/prod/mutation.yaml"] = mutation

	_, err := runBindingValidate(t, writeTree(t, files))
	require.NoError(t, err, "a value a policy may change cannot override the offline fallback")

	files["clusters/prod/mutation.yaml"] = strings.ReplaceAll(mutation, "- apps", "- other")
	_, err = runBindingValidate(t, writeTree(t, files))
	require.ErrorIs(t, err, workload.ErrKyvernoPolicyViolation)
}
