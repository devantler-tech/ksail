package workload_test

import (
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/cli/cmd/workload"
	"github.com/stretchr/testify/require"
)

const fluxSettingsComponent = "  components:\n    - ../components/settings\n"

const fluxSettingsPatch = `apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
patches:
  - patch: |-
      apiVersion: v1
      kind: ConfigMap
      metadata:
        name: app-settings
      data:
        delivery: composed
`

// fluxComposedBuildTree gives apps a patch whose target comes only from a
// component supplied by Flux. Overrides can add a second application.
func fluxComposedBuildTree(t *testing.T, extra string, overrides map[string]string) string {
	t.Helper()

	files := map[string]string{
		"clusters/prod/kustomization.yaml": kustomizationOf("apps.yaml"),
		"clusters/prod/apps.yaml": fluxKustomization(
			"apps", "flux-system", "apps", extra,
		),
		"apps/kustomization.yaml": fluxSettingsPatch,
		"components/settings/kustomization.yaml": `apiVersion: kustomize.config.k8s.io/v1alpha1
kind: Component
resources:
  - configmap.yaml
`,
		"components/settings/configmap.yaml": configMap("app-settings"),
	}

	maps.Copy(files, overrides)

	return writeTree(t, files)
}

func runFluxComposedBuildValidate(
	t *testing.T,
	root string,
	args ...string,
) error {
	t.Helper()

	_, err := runValidate(t, append([]string{
		root, "--skip-helm-render", "--schema-location-mode", "only",
	}, args...)...)

	return err
}

func TestValidateFluxCompositionSuppliesStandalonePatchTarget(t *testing.T) {
	t.Parallel()

	for _, kyverno := range []string{"true", "false"} {
		t.Run("kyverno="+kyverno, func(t *testing.T) {
			t.Parallel()

			root := fluxComposedBuildTree(t, fluxSettingsComponent, nil)
			err := runFluxComposedBuildValidate(t, root,
				"--kyverno-policies="+kyverno, "--schema-location", t.TempDir())

			require.NoError(t, err)
		})
	}
}

func TestValidateFluxCompositionKeepsRequiredBuildFailures(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		fields    string
		overrides map[string]string
	}{
		"composed build fails": {
			fields: "  components:\n    - ../components/missing\n",
		},
		"another entry includes the folder": {
			fields: fluxSettingsComponent,
			overrides: map[string]string{
				"clusters/direct/kustomization.yaml": kustomizationOf("../../apps"),
			},
		},
		"folder is unbound": {
			fields: fluxSettingsComponent,
			overrides: map[string]string{
				"clusters/prod/apps.yaml": configMap("not-a-flux-binding"),
			},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			root := fluxComposedBuildTree(t, test.fields, test.overrides)
			err := runFluxComposedBuildValidate(t, root,
				"--kyverno-policies=false", "--schema-location", t.TempDir())

			require.ErrorContains(t, err, "apps: build failed")
		})
	}
}

func TestValidateFluxCompositionSuppliedResourceReachesSchema(t *testing.T) {
	t.Parallel()

	root := fluxComposedBuildTree(t, fluxSettingsComponent, nil)
	schemas := t.TempDir()
	schema := `{"type":"object","properties":{"data":{"type":"object","properties":{
		"delivery":{"type":"integer"}}}}}`
	require.NoError(
		t,
		os.WriteFile(filepath.Join(schemas, "configmap_v1.json"), []byte(schema), 0o600),
	)

	location := filepath.Join(schemas, "{{.ResourceKind}}_{{.ResourceAPIVersion}}.json")
	err := runFluxComposedBuildValidate(t, root,
		"--kyverno-policies=false", "--schema-location", location)

	require.ErrorContains(t, err, "problem validating schema")
	require.ErrorContains(t, err, "/data/delivery")
	require.NotErrorIs(t, err, workload.ErrBuildFailed)
}

func TestValidateFluxCompositionSuppliedResourceReachesCEL(t *testing.T) {
	t.Parallel()

	const rules = `rules:
  - name: no-composed-delivery
    expression: 'object.kind != "ConfigMap" || !has(object.data.delivery)'
    message: "delivery came from the composed output"
    severity: error
`

	root := fluxComposedBuildTree(t, fluxSettingsComponent, nil)
	err := runFluxComposedBuildValidate(t, root,
		"--kyverno-policies=false", "--schema-location", t.TempDir(),
		"--rules", writeRulesFile(t, rules))

	require.ErrorIs(t, err, workload.ErrCELRuleViolation)
	require.ErrorContains(t, err, "no-composed-delivery")
	require.NotErrorIs(t, err, workload.ErrBuildFailed)
}

func TestValidateFluxCompositionSharesPolicyFromFolderThatNeedsComposition(t *testing.T) {
	t.Parallel()

	root := fluxComposedBuildTree(t, fluxSettingsComponent, map[string]string{
		"clusters/prod/kustomization.yaml": kustomizationOf("apps.yaml", "tenant.yaml"),
		"clusters/prod/tenant.yaml": fluxKustomization(
			"tenant", "flux-system", "tenant", "  serviceAccountName: tenant\n",
		),
		"apps/kustomization.yaml": strings.Replace(
			fluxSettingsPatch, "patches:", "resources:\n  - policy.yaml\npatches:", 1,
		),
		"apps/policy.yaml":          onlyFluxControllerPolicy,
		"tenant/kustomization.yaml": kustomizationOf("configmap.yaml"),
		"tenant/configmap.yaml":     configMap("tenant-settings"),
	})
	err := runFluxComposedBuildValidate(t, root,
		"--kyverno-policies", "--schema-location", t.TempDir())

	require.ErrorIs(t, err, workload.ErrKyvernoPolicyViolation)
	require.ErrorContains(t, err, "ConfigMap/tenant-settings")
	require.ErrorContains(t, err, "platform-only-configmaps")
	require.NotErrorIs(t, err, workload.ErrBuildFailed)
}
