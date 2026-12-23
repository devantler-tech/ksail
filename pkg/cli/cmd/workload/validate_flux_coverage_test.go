package workload_test

import (
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const fluxCoverageConfig = `apiVersion: ksail.io/v1alpha1
kind: Cluster
metadata:
  name: test
spec:
  cluster:
    gitOpsEngine: Flux
    policyEngine: Kyverno
  workload:
    sourceDirectory: .
    kustomizationFile: clusters/prod
`

//nolint:paralleltest // t.Chdir cannot be combined with t.Parallel.
func TestValidateRequireFluxWorkloads(t *testing.T) {
	const (
		pinnedImage = "nginx:1.27.0"
		noImages    = `Flux overlay "clusters/prod" has no reachable workload images`
	)

	suspended := fluxCoverageLayer(floatingDeployment(pinnedImage))
	suspended["clusters/prod/apps.yaml"] = fluxKustomization(
		"prod", "flux-system", "./prod-apps", "  suspend: true\n",
	)

	tests := []struct {
		name       string
		prod       map[string]string
		sourceWide bool
		want       string
	}{
		{
			name:       "source-wide validation remains available",
			sourceWide: true,
		},
		{
			name: "missing overlay does not borrow coverage from another environment",
			want: `Flux overlay "clusters/prod" does not exist`,
		},
		{
			name: "empty overlay",
			prod: map[string]string{
				"clusters/prod/kustomization.yaml": "apiVersion: kustomize.config.k8s.io/v1beta1\n" +
					"kind: Kustomization\nresources: []\n",
			},
			want: noImages,
		},
		{
			name: "config map with image data does not count",
			prod: fluxCoverageLayer(configMap("settings") + "  image: " + pinnedImage + "\n"),
			want: noImages,
		},
		{
			name: "suspended binding does not count",
			prod: suspended,
			want: noImages,
		},
		{
			name: "bound workload passes",
			prod: fluxCoverageLayer(floatingDeployment(pinnedImage)),
		},
		{
			name: "bound workload still fails its policy",
			prod: fluxCoverageLayer(floatingDeployment("nginx:latest")),
			want: `policy "no-floating-tags"`,
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			checkFluxWorkloadCoverage(t, testCase.prod, testCase.sourceWide, testCase.want)
		})
	}
}

//nolint:paralleltest // t.Chdir cannot be combined with t.Parallel.
func TestValidateRequireFluxWorkloadsDirect(t *testing.T) {
	files := map[string]string{
		"clusters/prod/kustomization.yaml": kustomizationOf("deployment.yaml"),
		"clusters/prod/deployment.yaml":    floatingDeployment("nginx:1.27.0"),
	}

	t.Run("included", func(t *testing.T) {
		checkFluxWorkloadCoverage(t, files, false, "")
	})
	t.Run("skipped kind", func(t *testing.T) {
		checkFluxWorkloadCoverage(
			t,
			files,
			false,
			"no reachable workload images",
			"--skip-kinds=Deployment",
		)
	})
	t.Run("skipped qualified kind", func(t *testing.T) {
		checkFluxWorkloadCoverage(
			t, files, false, "no reachable workload images",
			"--skip-kinds=apps/v1/Deployment", "--kyverno-policies=false",
		)
	})
}

//nolint:paralleltest // t.Chdir cannot be combined with t.Parallel.
func TestValidateRequireFluxWorkloadsStandaloneEntrypoint(t *testing.T) {
	files := fluxCoverageLayer(floatingDeployment("nginx:1.27.0"))
	files["clusters/preview/kustomization.yaml"] = kustomizationOf("../prod") + `patches:
  - target:
      group: kustomize.toolkit.fluxcd.io
      kind: Kustomization
      name: prod
    patch: |-
      - op: replace
        path: /spec/path
        value: ./preview-apps
`
	files["preview-apps/kustomization.yaml"] = kustomizationOf("configmap.yaml")
	files["preview-apps/configmap.yaml"] = configMap("preview")

	checkFluxWorkloadCoverage(t, files, false, "")
}

//nolint:paralleltest // t.Chdir cannot be combined with t.Parallel.
func TestValidateRequireFluxWorkloadsRenderedList(t *testing.T) {
	const heading = "apiVersion: v1\nkind: List\nitems:\n- "

	deployment := strings.TrimSpace(floatingDeployment("nginx:1.27.0"))
	chart := writeTree(t, map[string]string{
		"Chart.yaml":          "apiVersion: v2\nname: list-chart\nversion: 0.1.0\n",
		"templates/list.yaml": heading + strings.ReplaceAll(deployment, "\n", "\n  ") + "\n",
	})
	root := writeTree(t, map[string]string{"ksail.yaml": fluxCoverageConfig})
	dir := filepath.Join(root, "clusters", "prod")
	require.NoError(t, os.MkdirAll(dir, 0o750))
	writeKustomizationFiles(t, dir, chart)
	t.Chdir(root)

	t.Run("workload item counts", func(t *testing.T) {
		_, err := runValidate(
			t,
			"clusters/prod",
			"--require-flux-workloads",
			"--kyverno-policies=false",
			"--skip-kinds=OCIRepository,HelmRelease",
			"--ignore-missing-schemas=false",
		)
		require.NoError(t, err)
	})
	t.Run("skipped workload item does not count", func(t *testing.T) {
		_, err := runValidate(
			t,
			"clusters/prod",
			"--require-flux-workloads",
			"--kyverno-policies=false",
			"--skip-kinds=OCIRepository,HelmRelease,apps/v1/Deployment",
			"--ignore-missing-schemas=false",
		)
		require.ErrorContains(t, err, "no reachable workload images")
	})
}

func checkFluxWorkloadCoverage(
	t *testing.T, prod map[string]string, sourceWide bool, want string, extraArgs ...string,
) {
	t.Helper()

	files := map[string]string{
		"ksail.yaml":                        fluxCoverageConfig,
		"clusters/other/kustomization.yaml": kustomizationOf("apps.yaml"),
		"clusters/other/apps.yaml": fluxKustomization(
			"other",
			"flux-system",
			"./other-apps",
			"",
		),
		"other-apps/kustomization.yaml": kustomizationOf("deployment.yaml"),
		"other-apps/deployment.yaml":    floatingDeployment("nginx:1.27.0"),
	}
	maps.Copy(files, prod)
	t.Chdir(writeTree(t, files))

	args := []string{"--require-flux-workloads"}
	if sourceWide {
		args = nil
	}

	_, err := runValidate(t, append(args, extraArgs...)...)
	if want == "" {
		require.NoError(t, err)

		return
	}

	require.ErrorContains(t, err, want)
}

func fluxCoverageLayer(resource string) map[string]string {
	return map[string]string{
		"clusters/prod/kustomization.yaml": kustomizationOf("apps.yaml", "policy.yaml"),
		"clusters/prod/apps.yaml": fluxKustomization(
			"prod",
			"flux-system",
			"./prod-apps",
			"",
		),
		"clusters/prod/policy.yaml":    noFloatingTagsPolicy("Deny"),
		"prod-apps/kustomization.yaml": kustomizationOf("apps.yaml"),
		"prod-apps/apps.yaml": fluxKustomization(
			"nested-apps",
			"flux-system",
			"./nested-apps",
			"",
		),
		"nested-apps/kustomization.yaml": kustomizationOf("resource.yaml"),
		"nested-apps/resource.yaml":      resource,
	}
}
