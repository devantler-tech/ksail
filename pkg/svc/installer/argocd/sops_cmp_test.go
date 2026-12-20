package argocdinstaller_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	argocdinstaller "github.com/devantler-tech/ksail/v7/pkg/svc/installer/argocd"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"
)

func TestSOPSPluginStopsRenderingWhenDecryptionFails(t *testing.T) {
	t.Parallel()

	if runtime.GOOS == "windows" {
		t.Skip("the ArgoCD plugin runs a POSIX shell in its container")
	}

	var values struct {
		Configs struct {
			CMP struct {
				Plugins map[string]struct {
					Generate struct {
						Args []string
					}
				}
			}
		}
	}

	err := yaml.Unmarshal([]byte(argocdinstaller.BuildSOPSValuesYaml()), &values)
	require.NoError(t, err)

	args := values.Configs.CMP.Plugins["kustomize-sops"].Generate.Args
	require.Len(t, args, 1)

	for _, mode := range []string{"plain manifests", "Kustomize"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			assertDecryptionStopsRender(t, args[0], mode == "Kustomize")
		})
	}
}

func assertDecryptionStopsRender(t *testing.T, script string, kustomize bool) {
	t.Helper()

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "generate.sh"), []byte(script), 0o600))
	require.NoError(
		t,
		os.WriteFile(filepath.Join(dir, "secret.enc.yaml"), []byte("sops: {}\n"), 0o600),
	)

	if kustomize {
		require.NoError(
			t,
			os.WriteFile(filepath.Join(dir, "kustomization.yaml"), []byte("{}\n"), 0o600),
		)
	}

	require.NoError(
		t,
		os.WriteFile(
			filepath.Join(dir, "sops"),
			[]byte("#!/bin/sh\n: > decrypt-attempted\nexit 1\n"),
			0o700,
		),
	)
	require.NoError(
		t,
		os.WriteFile(
			filepath.Join(dir, "kustomize"),
			[]byte("#!/bin/sh\necho unexpected-render\n"),
			0o700,
		),
	)

	command := exec.CommandContext(t.Context(), "sh", "./generate.sh")
	command.Dir = dir
	command.Env = append(os.Environ(), "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	output, err := command.CombinedOutput()
	require.Error(t, err)
	require.FileExists(t, filepath.Join(dir, "decrypt-attempted"))
	assert.Empty(t, output)
}

func TestShouldEnableSOPS(t *testing.T) {
	tests := []struct {
		name string
		sops v1alpha1.SOPS
		env  map[string]string // environment variables to set
		want bool
	}{
		{
			name: "explicitly disabled returns false",
			sops: v1alpha1.SOPS{Enabled: v1alpha1.SOPSEnabledDisabled},
			want: false,
		},
		{
			name: "explicitly enabled returns true",
			sops: v1alpha1.SOPS{
				Enabled: v1alpha1.SOPSEnabledEnabled,
				Env:     v1alpha1.SOPSEnv{Var: "NONEXISTENT_KEY_99999"},
			},
			want: true,
		},
		{
			name: "auto-detect with key available returns true",
			sops: v1alpha1.SOPS{Env: v1alpha1.SOPSEnv{Var: "TEST_ARGOCD_CMP_SOPS_KEY"}},
			env: map[string]string{
				"TEST_ARGOCD_CMP_SOPS_KEY": "AGE-SECRET-KEY-1TESTKEY" +
					"000000000000000000000000000000000000000000000000",
			},
			want: true,
		},
		{
			name: "auto-detect with no key returns false",
			sops: v1alpha1.SOPS{
				Env: v1alpha1.SOPSEnv{Var: "TEST_ARGOCD_CMP_SOPS_NONEXISTENT_99999"},
			},
			env: map[string]string{
				"SOPS_AGE_KEY_FILE": "/tmp/nonexistent-ksail-argocd-cmp-test.txt",
			},
			want: false,
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			for k, v := range testCase.env {
				t.Setenv(k, v)
			}

			got := argocdinstaller.ShouldEnableSOPS(testCase.sops)
			assert.Equal(t, testCase.want, got)
		})
	}
}

func TestBuildSOPSValuesYaml(t *testing.T) {
	t.Parallel()

	yaml := argocdinstaller.BuildSOPSValuesYaml()

	require.NotEmpty(t, yaml)

	// Verify CMP plugin configuration is present
	assert.Contains(t, yaml, "configs:")
	assert.Contains(t, yaml, "cmp:")
	assert.Contains(t, yaml, "create: true")
	assert.Contains(t, yaml, "kustomize-sops:")
	assert.Contains(t, yaml, "discover:")
	assert.Contains(t, yaml, "generate:")

	// Verify content-based SOPS detection (grep for sops: metadata)
	assert.Contains(t, yaml, "grep -l '^sops:'")

	// Verify init container for SOPS binary (uses official image)
	assert.Contains(t, yaml, "install-sops")
	assert.Contains(t, yaml, "ghcr.io/getsops/sops:")
	assert.Contains(t, yaml, "custom-tools")

	// Verify CMP sidecar container
	assert.Contains(t, yaml, "cmp-kustomize-sops")
	assert.Contains(t, yaml, "argocd-cmp-server")
	assert.Contains(t, yaml, "SOPS_AGE_KEY_FILE")
	assert.Contains(t, yaml, "/sops/age/sops.agekey")

	// Verify sops-age secret volume with optional flag
	assert.Contains(t, yaml, "sops-age")
	assert.Contains(t, yaml, "optional: true")

	// Verify Kustomize + plain YAML fallback
	assert.Contains(t, yaml, "kustomize build .")
	assert.Contains(t, yaml, "kustomization.yaml")

	// Verify ArgoCD image is used for sidecar
	assert.Contains(t, yaml, "quay.io/argoproj/argocd:")
}

func TestBuildSOPSValuesYaml_SOPSVersionPresent(t *testing.T) {
	t.Parallel()

	yaml := argocdinstaller.BuildSOPSValuesYaml()

	// Verify the SOPS version is included in the init container image tag
	assert.Regexp(t, `getsops/sops:v\d+\.\d+\.\d+-alpine`, yaml)
}
