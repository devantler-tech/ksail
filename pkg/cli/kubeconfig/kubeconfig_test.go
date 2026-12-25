package kubeconfig_test

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/cli/kubeconfig"
	"github.com/gkampitakis/go-snaps/snaps"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGetKubeconfigPathFromConfig_SpecifiedPath(t *testing.T) {
	t.Parallel()

	cfg := &v1alpha1.Cluster{
		Spec: v1alpha1.Spec{
			Cluster: v1alpha1.ClusterSpec{
				Connection: v1alpha1.Connection{
					Kubeconfig: "/custom/kubeconfig",
				},
			},
		},
	}

	got, err := kubeconfig.GetKubeconfigPathFromConfig(cfg)
	require.NoError(t, err)
	assert.Equal(t, "/custom/kubeconfig", got)
}

func TestGetKubeconfigPathFromConfig_TildeExpansion(t *testing.T) {
	t.Parallel()

	homeDir, err := os.UserHomeDir()
	require.NoError(t, err)

	cfg := &v1alpha1.Cluster{
		Spec: v1alpha1.Spec{
			Cluster: v1alpha1.ClusterSpec{
				Connection: v1alpha1.Connection{
					Kubeconfig: "~/.kube/my-config",
				},
			},
		},
	}

	got, err := kubeconfig.GetKubeconfigPathFromConfig(cfg)
	require.NoError(t, err)
	assert.NotContains(t, got, "~")
	assert.True(t, filepath.IsAbs(got))

	snapshotPath := "HOME" + got[len(homeDir):]
	snaps.MatchSnapshot(t, snapshotPath)
}

func TestGetKubeconfigPathFromConfig_EmptyReturnsDefault(t *testing.T) {
	t.Parallel()

	homeDir, err := os.UserHomeDir()
	require.NoError(t, err)

	cfg := &v1alpha1.Cluster{
		Spec: v1alpha1.Spec{
			Cluster: v1alpha1.ClusterSpec{
				Connection: v1alpha1.Connection{
					Kubeconfig: "",
				},
			},
		},
	}

	got, err := kubeconfig.GetKubeconfigPathFromConfig(cfg)
	require.NoError(t, err)
	assert.NotEmpty(t, got)
	assert.True(t, filepath.IsAbs(got))

	snapshotPath := "HOME" + got[len(homeDir):]
	snaps.MatchSnapshot(t, snapshotPath)
}

func TestGetKubeconfigPathSilently(t *testing.T) {
	t.Parallel()

	// GetKubeconfigPathSilently should not panic and should return a valid path
	// even when there's no ksail.yaml config file
	path := kubeconfig.GetKubeconfigPathSilently(nil)

	// Should return the default kubeconfig path when no config is found
	assert.NotEmpty(t, path)
	assert.True(t, filepath.IsAbs(path), "path should be absolute")
	assert.Contains(t, path, ".kube")
}

// TestGetKubeconfigPathSilently_FollowsKubeconfigEnv covers the workload commands, which must read
// the file cluster create writes, also when the project cannot be loaded.
func TestGetKubeconfigPathSilently_FollowsKubeconfigEnv(t *testing.T) {
	for name, content := range map[string]string{
		"readable project":   "apiVersion: ksail.io/v1alpha1\nkind: Cluster\n",
		"unreadable project": "spec: [",
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			t.Chdir(dir)

			want := filepath.Join(dir, "own-kubeconfig")
			t.Setenv("KUBECONFIG", want)
			require.NoError(
				t,
				os.WriteFile(filepath.Join(dir, "ksail.yaml"), []byte(content), 0o600),
			)

			assert.Equal(t, want, kubeconfig.GetKubeconfigPathSilently(nil))
		})
	}
}

// TestGetKubeconfigPathSilently_ExpandsKubeconfigEnv checks that a relative path follows the current
// folder, as in kubectl, and that ~ is the home folder.
//
//nolint:paralleltest // t.Chdir and t.Setenv do not work in parallel tests.
func TestGetKubeconfigPathSilently_ExpandsKubeconfigEnv(t *testing.T) {
	t.Chdir(t.TempDir())

	workingDir, err := os.Getwd()
	require.NoError(t, err)

	homeDir, err := os.UserHomeDir()
	require.NoError(t, err)

	for value, want := range map[string]string{
		"own":        filepath.Join(workingDir, "own"),
		"~/own/file": filepath.Join(homeDir, "own", "file"),
	} {
		t.Setenv("KUBECONFIG", value)
		assert.Equal(t, want, kubeconfig.GetKubeconfigPathSilently(nil))
	}
}

// TestGetKubeconfigPath_StopsWhenProjectCannotBeLoaded keeps a command from working on the cluster
// of KUBECONFIG when the project's own choice cannot be read.
func TestGetKubeconfigPath_StopsWhenProjectCannotBeLoaded(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv("KUBECONFIG", "/other/cluster")

	path, err := kubeconfig.GetKubeconfigPath(nil)
	require.NoError(t, err, "no ksail.yaml")
	assert.Equal(t, "/other/cluster", path)

	project := filepath.Join(dir, "ksail.yaml")
	require.NoError(t, os.WriteFile(project, []byte("spec: [not: a: cluster\n"), 0o600))

	_, err = kubeconfig.GetKubeconfigPath(nil)
	require.ErrorContains(t, err, "ksail.yaml")
}

// TestGetKubeconfigPath_WarnsAboutIgnoredKeys covers the settings that choose the cluster: with a
// misspelled one, the command works on another cluster than the project means to name.
func TestGetKubeconfigPath_WarnsAboutIgnoredKeys(t *testing.T) {
	for misspelled, intended := range map[string]string{
		"kubeconfg": "kubeconfig", "contxt": "context",
	} {
		t.Run(misspelled, func(t *testing.T) {
			t.Chdir(t.TempDir())
			t.Setenv("KUBECONFIG", "/other/cluster")
			require.NoError(t, os.WriteFile("ksail.yaml", []byte(
				"spec:\n  cluster:\n    connection:\n      "+misspelled+": mine\n",
			), 0o600))

			var output, errorOutput bytes.Buffer

			cmd := &cobra.Command{Use: "get"}
			cmd.SetOut(&output)
			cmd.SetErr(&errorOutput)

			assert.Equal(t, "/other/cluster", kubeconfig.GetKubeconfigPathSilently(cmd))
			assert.Empty(t, errorOutput.String(), "shell completion stays silent")

			for range 2 {
				path, err := kubeconfig.GetKubeconfigPath(cmd)
				require.NoError(t, err)
				assert.Equal(t, "/other/cluster", path)
			}

			assert.Empty(t, output.String(), "a script can read the output")
			assert.Equal(t, 1, strings.Count(
				errorOutput.String(), "unknown key in ksail.yaml is ignored",
			))
			assert.Contains(t, errorOutput.String(), "field: spec.cluster.connection."+misspelled)
			assert.Contains(t, errorOutput.String(), "did you mean '"+intended+"'?")
		})
	}
}

// TestGetKubeconfigPath_StopsAtABrokenProjectLink covers a ksail.yaml whose target is gone. It must not
// count as missing, not even when a folder above holds another project.
func TestGetKubeconfigPath_StopsAtABrokenProjectLink(t *testing.T) {
	parent := t.TempDir()
	dir := filepath.Join(parent, "project")
	require.NoError(t, os.Mkdir(dir, 0o750))
	require.NoError(
		t,
		os.WriteFile(filepath.Join(parent, "ksail.yaml"), []byte("spec: {}\n"), 0o600),
	)
	require.NoError(t, os.Symlink("gone.yaml", filepath.Join(dir, "ksail.yaml")))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "other.yaml"), []byte("spec: {}\n"), 0o600))
	t.Chdir(dir)
	t.Setenv("KUBECONFIG", "/other/cluster")

	_, err := kubeconfig.GetKubeconfigPath(nil)
	require.ErrorIs(t, err, os.ErrNotExist)
	require.ErrorContains(t, err, filepath.Join("project", "ksail.yaml"))
	assert.Equal(t, "/other/cluster", kubeconfig.GetKubeconfigPathSilently(nil), "completion")

	cmd := &cobra.Command{Use: "get"}
	cmd.Flags().String("config", "other.yaml", "")

	_, err = kubeconfig.GetKubeconfigPath(cmd)
	require.NoError(t, err, "--config names another file")
}

// TestGetKubeconfigPath_WarnsAboutAnEmptyProject covers a ksail.yaml that was cut off, for example by a
// full disk.
func TestGetKubeconfigPath_WarnsAboutAnEmptyProject(t *testing.T) {
	for name, test := range map[string]struct{ content, warning string }{
		"empty":           {"", "ksail.yaml holds no settings"},
		"only a comment":  {"---\n# spec:\n", "ksail.yaml holds no settings"},
		"second document": {"---\n---\nspec: {}\n", "only the first YAML document"},
		"some content":    {"kind: Cluster\n", ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			t.Setenv("KUBECONFIG", "/other/cluster")
			require.NoError(t, os.WriteFile("ksail.yaml", []byte(test.content), 0o600))

			var errorOutput bytes.Buffer

			cmd := &cobra.Command{Use: "get"}
			cmd.SetErr(&errorOutput)

			_, err := kubeconfig.GetKubeconfigPath(cmd)
			require.NoError(t, err)

			if test.warning == "" {
				assert.Empty(t, errorOutput.String())
			} else {
				assert.Contains(t, errorOutput.String(), test.warning)
				assert.Equal(t, 1, strings.Count(errorOutput.String(), "⚠"))
			}
		})
	}
}
