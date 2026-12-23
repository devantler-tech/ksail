package k8s_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/k8s"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHostOptionsConfiguredValues(t *testing.T) {
	const customKubeconfigEnv, customContextEnv = "MY_KUBECONFIG", "MY_CONTEXT"

	tests := map[string]struct {
		options        k8s.HostOptions
		env            map[string]string
		wantKubeconfig string
		wantContext    string
	}{
		"default variables without a ksail.yaml": {
			env: map[string]string{
				k8s.HostKubeconfigEnvVar: "/env/config", k8s.HostContextEnvVar: "env",
			},
			wantKubeconfig: "/env/config",
			wantContext:    "env",
		},
		"named variables win over configured values": {
			options: k8s.HostOptions{
				Kubeconfig: "/yaml/config", KubeconfigEnvVar: k8s.HostKubeconfigEnvVar,
				Context: "yaml", ContextEnvVar: k8s.HostContextEnvVar,
			},
			env: map[string]string{
				k8s.HostKubeconfigEnvVar: "/env/config", k8s.HostContextEnvVar: "env",
			},
			wantKubeconfig: "/env/config",
			wantContext:    "env",
		},
		"configured variable names win over the defaults": {
			options: k8s.HostOptions{
				KubeconfigEnvVar: customKubeconfigEnv, ContextEnvVar: customContextEnv,
			},
			env: map[string]string{
				k8s.HostKubeconfigEnvVar: "/env/config", k8s.HostContextEnvVar: "env",
				customKubeconfigEnv: "/custom/config", customContextEnv: "custom",
			},
			wantKubeconfig: "/custom/config",
			wantContext:    "custom",
		},
		"configured values win over variables nobody named": {
			options: k8s.HostOptions{Kubeconfig: "/yaml/config", Context: "yaml"},
			env: map[string]string{
				k8s.HostKubeconfigEnvVar: "/env/config", k8s.HostContextEnvVar: "env",
			},
			wantKubeconfig: "/yaml/config",
			wantContext:    "yaml",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			for _, variable := range []string{
				k8s.HostKubeconfigEnvVar, k8s.HostContextEnvVar,
				customKubeconfigEnv, customContextEnv,
			} {
				t.Setenv(variable, test.env[variable])
			}

			assert.Equal(t, test.wantKubeconfig, test.options.ConfiguredKubeconfig())
			assert.Equal(t, test.wantContext, test.options.ConfiguredContext())
		})
	}
}

func TestHostOptionsNothingChosen(t *testing.T) {
	t.Setenv(k8s.HostKubeconfigEnvVar, "")
	t.Setenv(k8s.HostContextEnvVar, "")

	assert.Empty(t, k8s.HostOptions{}.ConfiguredKubeconfig())
	assert.Empty(t, k8s.HostOptions{}.ConfiguredContext())
}

func TestHostOptionsEffectiveContext(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config")
	require.NoError(t, os.WriteFile(path, []byte("current-context: from-file\n"), 0o600))
	t.Setenv(k8s.HostKubeconfigEnvVar, path)
	t.Setenv(k8s.HostContextEnvVar, "")

	current, err := k8s.HostOptions{}.EffectiveContext()
	require.NoError(t, err)
	assert.Equal(t, "from-file", current)

	t.Setenv(k8s.HostContextEnvVar, "chosen")

	chosen, err := k8s.HostOptions{}.EffectiveContext()
	require.NoError(t, err)
	assert.Equal(t, "chosen", chosen)
}
