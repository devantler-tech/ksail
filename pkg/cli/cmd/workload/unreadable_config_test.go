package workload_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/cli/cmd/workload"
	"github.com/stretchr/testify/require"
)

// TestWorkloadCommandsStopWhenProjectCannotBeLoaded checks that no command falls back to the cluster
// of KUBECONFIG when ksail.yaml is there but cannot be loaded.
//
//nolint:paralleltest // t.Chdir and t.Setenv do not work in parallel tests.
func TestWorkloadCommandsStopWhenProjectCannotBeLoaded(t *testing.T) {
	const message = "resolve kubeconfig"

	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv("KUBECONFIG", filepath.Join(dir, "other-cluster"))
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "ksail.yaml"), []byte("spec: [not: a: cluster\n"), 0o600,
	))

	for _, args := range [][]string{
		{"delete", "deployment", "web"},
		{"get", "pods"},
		{"create", "namespace", "web"},
		{"create", "source", "git", "web", "--url=https://example.com/web.git"},
		{"rollout", "status", "deployment/web"},
		{"edit", "deployment/web"},
		{"debug", "--host=node1"},
		{"install", "web", "./chart"},
		{"mirror", "web", "--port=80"},
	} {
		t.Run(strings.Join(args[:2], " "), func(t *testing.T) {
			cmd := workload.NewWorkloadCmd()
			cmd.SetArgs(args)
			require.ErrorContains(t, cmd.Execute(), message)
		})
	}
}

// TestHostDebugUsesTheNamedKubeconfig checks that a shell on a node opens on the cluster of
// --kubeconfig, also when the project cannot be loaded.
//
//nolint:paralleltest // t.Chdir and t.Setenv do not work in parallel tests.
func TestHostDebugUsesTheNamedKubeconfig(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv("KUBECONFIG", filepath.Join(dir, "other-cluster"))
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "ksail.yaml"), []byte("spec: [not: a: cluster\n"), 0o600,
	))

	cmd := workload.NewWorkloadCmd()
	cmd.SetArgs([]string{"debug", "--host=node1", "--kubeconfig=named-cluster"})

	err := cmd.Execute()
	require.ErrorContains(t, err, "detect cluster info")
	require.ErrorContains(t, err, "named-cluster")
}

// TestWorkloadCommandNamesTheFileWithAWrongValue covers a file that is valid YAML but has text where
// a number belongs.
//
//nolint:paralleltest // t.Chdir does not work in parallel tests.
func TestWorkloadCommandNamesTheFileWithAWrongValue(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "ksail.yaml"),
		[]byte("spec:\n  cluster:\n    controlPlanes: many\n"), 0o600,
	))

	cmd := workload.NewWorkloadCmd()
	cmd.SetArgs([]string{"get", "pods"})

	err := cmd.Execute()
	require.ErrorContains(t, err, "resolve kubeconfig")
	require.ErrorContains(t, err, "ksail.yaml")
}
