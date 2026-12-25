package kwokprovisioner_test

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/runner"
	kwokprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/kwok"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// TestCreateAndDeleteUseChosenKubeconfig covers a file from the project and several files in KUBECONFIG,
// which kwokctl would read as one file name.
//
//nolint:paralleltest // t.Setenv does not work in parallel tests.
func TestCreateAndDeleteUseChosenKubeconfig(t *testing.T) {
	dir := t.TempDir()
	first := filepath.Join(dir, "first")

	t.Setenv("KUBECONFIG", first+string(os.PathListSeparator)+filepath.Join(dir, "second"))

	for name, testCase := range map[string]struct{ chosen, want string }{
		"file from the project":       {chosen: "/project/kubeconfig", want: "/project/kubeconfig"},
		"several files in KUBECONFIG": {want: first},
	} {
		t.Run(name, func(t *testing.T) {
			mockRunner := runner.NewMockCommandRunner(t)
			mockRunner.EXPECT().
				Run(mock.Anything, mock.Anything, mock.MatchedBy(func(args []string) bool {
					flag := slices.Index(args, "--kubeconfig")

					return flag >= 0 && flag+1 < len(args) && args[flag+1] == testCase.want
				})).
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

// TestKubernetesProvisionerPassesKubeconfigOn covers KWOK in a pod, where kwokctl must write the file
// that KSail reads afterwards.
func TestKubernetesProvisionerPassesKubeconfigOn(t *testing.T) {
	t.Parallel()

	provisioner := newKubernetesProvisionerForTest(t, "demo", "/project/kubeconfig")

	require.Equal(t, "/project/kubeconfig", provisioner.KubeconfigForTest())
}
