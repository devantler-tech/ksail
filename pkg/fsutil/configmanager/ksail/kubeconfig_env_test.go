package configmanager_test

import (
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	configmanagerinterface "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager"
	configmanager "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/ksail"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestLoad_KubeconfigOrder pins the order every command documents: the --kubeconfig flag, ksail.yaml,
// KUBECONFIG, then ~/.kube/config.
func TestLoad_KubeconfigOrder(t *testing.T) {
	const sep = string(os.PathListSeparator)

	tests := map[string]struct {
		args       []string
		configured string
		env        string
		ksailVar   string
		ignoreFile bool
		want       string
	}{
		"nothing set uses the default":  {want: v1alpha1.DefaultKubeconfigPath},
		"the config file sets it":       {configured: "/file", want: "/file"},
		"KUBECONFIG replaces default":   {env: "/env", want: "/env"},
		"the file wins over KUBECONFIG": {configured: "/file", env: "/env", want: "/file"},
		"an unset variable names no file": {
			configured: "${KSAIL_TEST_UNSET_KUBECONFIG}", env: "/env", want: "/env",
		},
		"the first named file is used": {env: sep + "/one" + sep + "/two", want: "/one"},
		"only separators name no file": {env: sep, want: v1alpha1.DefaultKubeconfigPath},
		"the flag wins over KUBECONFIG": {
			args: []string{"--kubeconfig=/flag"},
			env:  "/env",
			want: "/flag",
		},
		"the short KSail variable wins": {
			env: "/env", ksailVar: "KSAIL_SPEC_CONNECTION_KUBECONFIG", want: "/ksail",
		},
		"the long KSail variable wins": {
			env: "/env", ksailVar: "KSAIL_SPEC_CLUSTER_CONNECTION_KUBECONFIG", want: "/ksail",
		},
		"scaffolding ignores KUBECONFIG": {
			env: "/env", ignoreFile: true, want: v1alpha1.DefaultKubeconfigPath,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			t.Chdir(dir)
			t.Setenv("KUBECONFIG", test.env)

			if test.ksailVar != "" {
				t.Setenv(test.ksailVar, "/ksail")
			}

			assert.Equal(
				t,
				test.want,
				loadKubeconfigPath(t, dir, test.configured, test.ignoreFile, test.args),
			)
		})
	}
}

// loadKubeconfigPath loads a project in dir as a command does and returns its kubeconfig path.
func loadKubeconfigPath(
	t *testing.T,
	dir, configured string,
	ignoreFile bool,
	args []string,
) string {
	t.Helper()

	content := ksailClusterBaseYAML
	if configured != "" {
		content += "    connection:\n      kubeconfig: " + configured + "\n"
	}

	writeFile(t, filepath.Join(dir, "ksail.yaml"), content)

	cmd := &cobra.Command{Use: "test"}
	cmd.SetOut(io.Discard)

	manager := configmanager.NewCommandConfigManager(
		cmd,
		[]configmanager.FieldSelector[v1alpha1.Cluster]{
			configmanager.DefaultKubeconfigFieldSelector(),
		},
	)
	require.NoError(t, cmd.ParseFlags(args))

	cluster, err := manager.Load(configmanagerinterface.LoadOptions{
		Silent:                 true,
		IgnoreConfigFile:       ignoreFile,
		SkipDistributionConfig: true,
	})
	require.NoError(t, err)

	return cluster.Spec.Cluster.Connection.Kubeconfig
}
