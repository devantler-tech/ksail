package workload_test

import (
	"maps"
	"os"
	"path/filepath"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/cli/cmd/workload"
	"github.com/stretchr/testify/require"
)

// tenantNamespaceRule rejects a ConfigMap outside the tenant namespace, which
// only a Flux targetNamespace gives the base.
const tenantNamespaceRule = `rules:
  - name: in-tenant-namespace
    expression: >-
      object.kind != "ConfigMap" ||
      (has(object.metadata.namespace) && object.metadata.namespace == "tenant")
    message: "ConfigMaps belong in the tenant namespace"
    severity: error
`

const tenantNamespaceFailure = "in-tenant-namespace"

// judgedTree applies the apps base through a Flux Kustomization with extra under
// its spec. Every file in overrides replaces or adds to the tree.
func judgedTree(t *testing.T, extra string, overrides map[string]string) string {
	t.Helper()

	files := map[string]string{
		"clusters/prod/kustomization.yaml": kustomizationOf("apps.yaml"),
		"clusters/prod/apps.yaml": fluxKustomization(
			"apps", "flux-system", "apps", extra,
		),
		"apps/kustomization.yaml": kustomizationOf("configmap.yaml"),
		"apps/configmap.yaml":     configMap("app-settings"),
	}

	maps.Copy(files, overrides)

	return writeTree(t, files)
}

// runJudgedValidate validates root against tenantNamespaceRule without Helm
// rendering or a schema registry.
func runJudgedValidate(t *testing.T, root string, args ...string) (string, error) {
	t.Helper()

	return runValidate(t, append([]string{
		root, "--skip-helm-render", "--rules", writeRulesFile(t, tenantNamespaceRule),
		"--schema-location-mode", "only", "--schema-location", t.TempDir(),
	}, args...)...)
}

// A base that breaks a CEL rule only before its Flux composition is applied is
// judged on the composed output alone, with and without the Kyverno pass
// (devantler-tech/ksail#8589).
func TestValidateFluxBoundFolderIsJudgedComposed(t *testing.T) {
	t.Parallel()

	const inTenant = "  targetNamespace: tenant\n"

	include := map[string]string{
		"clusters/prod/kustomization.yaml": kustomizationOf("apps.yaml", "../../apps"),
	}

	tests := map[string]struct {
		extra     string
		overrides map[string]string
		want      string
	}{
		"composed output passes":  {extra: inTenant},
		"without the composition": {want: "apps: build failed"},
		"composed output fails too": {
			extra: "  targetNamespace: other\n", want: "ConfigMap/other/app-settings",
		},
		"an entry also includes the folder": {
			extra: inTenant, overrides: include, want: "apps: build failed",
		},
		"a file the folder does not list": {
			extra:     inTenant,
			want:      "apps/stray.yaml",
			overrides: stray(),
		},
		"an uncomposed folder fails": {
			extra:     inTenant,
			want:      "plain: build failed",
			overrides: otherTree(),
		},
	}

	for name, test := range tests {
		for _, kyverno := range []string{"true", "false"} {
			t.Run(name+" kyverno="+kyverno, func(t *testing.T) {
				t.Parallel()

				root := judgedTree(t, test.extra, test.overrides)

				_, err := runJudgedValidate(t, root, "--kyverno-policies="+kyverno)
				if test.want == "" {
					require.NoError(t, err)

					return
				}

				require.ErrorContains(t, err, tenantNamespaceFailure)
				require.ErrorContains(t, err, test.want)
			})
		}
	}
}

// stray adds a manifest no kustomization lists, so nothing composes it.
func stray() map[string]string {
	return map[string]string{"apps/stray.yaml": configMap("stray")}
}

// otherTree adds a second folder bound without a composition.
func otherTree() map[string]string {
	return map[string]string{
		"clusters/prod/kustomization.yaml": kustomizationOf("apps.yaml", "plain.yaml"),
		"clusters/prod/plain.yaml":         fluxKustomization("plain", "flux-system", "plain", ""),
		"plain/kustomization.yaml":         kustomizationOf("configmap.yaml"),
		"plain/configmap.yaml":             configMap("plain"),
	}
}

// Two Kustomizations that compose the folder differently leave it unjudged by
// either, so its own output keeps its checks even without the Kyverno pass.
func TestValidateFluxAmbiguousFolderKeepsItsOwnChecks(t *testing.T) {
	t.Parallel()

	root := judgedTree(t, "  targetNamespace: tenant\n", map[string]string{
		"clusters/prod/kustomization.yaml": kustomizationOf("apps.yaml", "again.yaml"),
		"clusters/prod/again.yaml": fluxKustomization(
			"again", "flux-system", "apps", "  targetNamespace: other\n",
		),
	})

	_, err := runJudgedValidate(t, root, "--kyverno-policies=false")
	require.ErrorContains(t, err, tenantNamespaceFailure)
}

// A base that breaks a rule on its own still reaches admission once its composed
// output passes, so a policy the composed output breaks is reported.
func TestValidateFluxBoundFolderReachesKyverno(t *testing.T) {
	t.Parallel()

	root := judgedTree(t, "  targetNamespace: tenant\n  serviceAccountName: tenant\n",
		map[string]string{
			"clusters/prod/kustomization.yaml": kustomizationOf("policy.yaml", "apps.yaml"),
			"clusters/prod/policy.yaml":        onlyFluxControllerPolicy,
		})

	_, err := runJudgedValidate(t, root, "--kyverno-policies")
	require.ErrorIs(t, err, workload.ErrKyvernoPolicyViolation)
	require.ErrorContains(t, err, "ConfigMap/tenant/app-settings")
	require.NotErrorIs(t, err, workload.ErrCELRuleViolation)
}

// A bound folder without any composition is built as confined to its source as
// Flux builds it: a file outside the source fails, a sibling inside it does not.
func TestValidateFluxBoundFolderIsConfinedToItsSource(t *testing.T) {
	t.Parallel()

	const outside = "../../outside/configmap.yaml"

	for _, test := range []struct {
		name, resource, file string
		fails                bool
	}{
		{"outside the source", outside, "../outside/configmap.yaml", true},
		{"a sibling inside it", "../shared/configmap.yaml", "shared/configmap.yaml", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			root := filepath.Join(t.TempDir(), "tree")

			for name, content := range map[string]string{
				"clusters/prod/kustomization.yaml": kustomizationOf("apps.yaml"),
				"clusters/prod/apps.yaml":          fluxKustomization("apps", "flux-system", "apps", ""),
				"apps/kustomization.yaml":          kustomizationOf(test.resource),
				test.file:                          configMap("shared"),
			} {
				path := filepath.Join(root, name)
				require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o750))
				require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
			}

			_, err := runBindingValidate(t, root)
			if !test.fails {
				require.NoError(t, err)

				return
			}

			require.ErrorContains(t, err, "apply Flux Kustomization flux-system/apps")
		})
	}
}
