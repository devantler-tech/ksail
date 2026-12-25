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

// TestLoad_KubeconfigOrder pins the order every command documents: the --kubeconfig flag, KUBECONFIG,
// ksail.yaml, then ~/.kube/config.
//

func TestLoad_KubeconfigOrder(t *testing.T) {
	const sep = string(os.PathListSeparator)

	tests := map[string]struct {
		args       []string
		configured string
		env        string
		ksailEnv   string
		ignoreFile bool
		want       string
	}{
		"nothing set uses the default":  {want: v1alpha1.DefaultKubeconfigPath},
		"the config file sets it":       {configured: "/file", want: "/file"},
		"KUBECONFIG replaces default":   {env: "/env", want: "/env"},
		"KUBECONFIG wins over the file": {configured: "/file", env: "/env", want: "/env"},
		"the first named file is used":  {env: sep + "/one" + sep + "/two", want: "/one"},
		"only separators name no file":  {configured: "/file", env: sep, want: "/file"},
		"the flag wins over KUBECONFIG": {
			args: []string{"--kubeconfig=/flag"},
			env:  "/env",
			want: "/flag",
		},
		"KSail's own variable wins": {env: "/env", ksailEnv: "/ksail", want: "/ksail"},
		"scaffolding ignores KUBECONFIG": {
			env: "/env", ignoreFile: true, want: v1alpha1.DefaultKubeconfigPath,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			t.Chdir(dir)
			t.Setenv("KUBECONFIG", test.env)
			t.Setenv("KSAIL_SPEC_CONNECTION_KUBECONFIG", test.ksailEnv)

			content := ksailClusterBaseYAML
			if test.configured != "" {
				content += "    connection:\n      kubeconfig: " + test.configured + "\n"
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
			require.NoError(t, cmd.ParseFlags(test.args))

			cluster, err := manager.Load(configmanagerinterface.LoadOptions{
				Silent:                 true,
				IgnoreConfigFile:       test.ignoreFile,
				SkipDistributionConfig: true,
			})
			require.NoError(t, err)
			assert.Equal(t, test.want, cluster.Spec.Cluster.Connection.Kubeconfig)
		})
	}
}
