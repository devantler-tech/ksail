package kwokprovisioner_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/runner"
	kwokprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/kwok"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func writeContextKubeconfig(t *testing.T, path, contextName string) {
	t.Helper()

	const (
		dirMode  = 0o700
		fileMode = 0o600
	)

	require.NoError(t, os.MkdirAll(filepath.Dir(path), dirMode))

	content := "apiVersion: v1\n" +
		"kind: Config\n" +
		"clusters:\n" +
		"- name: " + contextName + "\n" +
		"  cluster:\n" +
		"    server: https://127.0.0.1:6443\n" +
		"contexts:\n" +
		"- name: " + contextName + "\n" +
		"  context:\n" +
		"    cluster: " + contextName + "\n" +
		"    user: " + contextName + "\n" +
		"users:\n" +
		"- name: " + contextName + "\n" +
		"  user: {}\n" +
		"current-context: " + contextName + "\n"

	require.NoError(t, os.WriteFile(path, []byte(content), fileMode))
}

// TestCreateAndDeleteUseChosenKubeconfig covers a file from the project and several files in KUBECONFIG,
// which kwokctl would read as one file name.
//
//nolint:paralleltest // t.Setenv does not work in parallel tests.
func TestCreateAndDeleteUseChosenKubeconfig(t *testing.T) {
	dir := t.TempDir()
	first := filepath.Join(dir, "first")
	project := filepath.Join(dir, "project", "kubeconfig")

	t.Setenv("KUBECONFIG", first+string(os.PathListSeparator)+filepath.Join(dir, "second"))

	for name, testCase := range map[string]struct{ chosen, want string }{
		"file from the project":       {chosen: project, want: project},
		"several files in KUBECONFIG": {want: first},
	} {
		t.Run(name, func(t *testing.T) {
			mockRunner := runner.NewMockCommandRunner(t)
			mockRunner.EXPECT().
				Run(mock.Anything, mock.Anything, mock.MatchedBy(func(args []string) bool {
					flag := slices.Index(args, "--kubeconfig")

					return flag >= 0 && flag+1 < len(args) && args[flag+1] == testCase.want
				})).
				Run(func(_ context.Context, _ *cobra.Command, _ []string) {
					writeContextKubeconfig(t, testCase.want, "kwok-demo")
				}).
				Return(runner.CommandResult{}, nil).
				Twice()

			provisioner := kwokprovisioner.NewProvisioner("demo", "", nil).
				WithKubeconfig(testCase.chosen)
			provisioner.SetRunnerForTest(mockRunner)

			require.NoError(t, provisioner.CreateCluster(t.Context(), "demo"))
			require.NoError(t, provisioner.RunDeleteCommandForTest(t.Context()))
		})
	}
}

// TestCreateClusterFailsWhenKubeconfigMissingOrDamaged verifies that CreateCluster
// fails loudly and names the kubeconfig file when kwokctl could not write the context.
func TestCreateClusterFailsWhenKubeconfigMissingOrDamaged(t *testing.T) {
	t.Parallel()

	tests := map[string]func(t *testing.T, path string){
		"missing kubeconfig": func(_ *testing.T, _ string) {},
		"damaged kubeconfig": func(t *testing.T, path string) {
			t.Helper()

			require.NoError(t, os.WriteFile(path, []byte(":::not-valid-yaml"), 0o600))
		},
		"context not written": func(t *testing.T, path string) {
			t.Helper()

			writeContextKubeconfig(t, path, "kwok-other")
		},
	}

	for name, prepare := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			kubeconfigPath := filepath.Join(t.TempDir(), "kubeconfig")
			prepare(t, kubeconfigPath)

			mockRunner := runner.NewMockCommandRunner(t)
			mockRunner.EXPECT().
				Run(mock.Anything, mock.Anything, mock.Anything).
				Return(runner.CommandResult{}, nil).
				Once()

			provisioner := kwokprovisioner.NewProvisioner("demo", "", nil).
				WithKubeconfig(kubeconfigPath)
			provisioner.SetRunnerForTest(mockRunner)

			err := provisioner.CreateCluster(t.Context(), "demo")
			require.Error(t, err)
			require.ErrorContains(t, err, kubeconfigPath)
		})
	}
}

// TestKubernetesProvisionerPassesKubeconfigOn covers KWOK in a pod, where kwokctl must write the file
// that KSail reads afterwards.
func TestKubernetesProvisionerPassesKubeconfigOn(t *testing.T) {
	t.Parallel()

	provisioner := newKubernetesProvisionerForTest(t, "demo", "/project/kubeconfig")

	require.Equal(t, "/project/kubeconfig", provisioner.KubeconfigForTest())
}
