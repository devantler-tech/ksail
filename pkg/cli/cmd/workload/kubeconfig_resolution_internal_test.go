package workload

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestWrapWithKubeconfigResolution checks that a sub-command, which does not inherit the kubeconfig
// flag, still works with the project of --config, and that --kubeconfig works with a broken project.
//
//nolint:paralleltest // t.Chdir and t.Setenv do not work in parallel tests.
func TestWrapWithKubeconfigResolution(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv("KUBECONFIG", filepath.Join(dir, "leftover"))

	canonicalDir, err := filepath.EvalSymlinks(dir)
	require.NoError(t, err)

	for name, content := range map[string]string{
		"broken.yaml": "spec: [not: a: cluster\n",
		"other.yaml": "apiVersion: ksail.io/v1alpha1\nkind: Cluster\nspec:\n  cluster:\n    connection:\n" +
			"      kubeconfig: " + filepath.Join(canonicalDir, "project") + "\n",
	} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600))
	}

	for name, test := range map[string]struct {
		args []string
		want string
	}{
		"sub-command follows --config": {[]string{"child", "--config=other.yaml"}, "project"},
		"--kubeconfig with a broken project": {
			[]string{"--config=broken.yaml", "--kubeconfig=named"}, "named",
		},
	} {
		t.Run(name, func(t *testing.T) {
			var used string

			owner := &cobra.Command{Use: "owner"}
			run := func(*cobra.Command, []string) {
				used = owner.Flag("kubeconfig").Value.String()
			}

			owner.Run = run
			owner.PersistentFlags().String("config", "", "")
			owner.Flags().String("kubeconfig", "", "")
			owner.AddCommand(&cobra.Command{Use: "child", Run: run})
			wrapWithKubeconfigResolution(owner)
			owner.SetArgs(test.args)

			require.NoError(t, owner.Execute())
			assert.Equal(t, filepath.Join(canonicalDir, test.want), used)
		})
	}
}
