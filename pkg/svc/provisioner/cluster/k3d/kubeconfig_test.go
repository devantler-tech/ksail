package k3dprovisioner_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/runner"
	k3dprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/k3d"
	k3dlogger "github.com/k3d-io/k3d/v5/pkg/logger"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/tools/clientcmd"
)

// kubeconfigFor returns a kubeconfig that holds one cluster and has it as current context.
func kubeconfigFor(name, user string) []byte {
	return fmt.Appendf(nil, `apiVersion: v1
kind: Config
current-context: %[1]s
clusters:
- name: %[1]s
  cluster: {server: "https://127.0.0.1:1"}
contexts:
- name: %[1]s
  context: {cluster: %[1]s, user: %[2]s}
users:
- name: %[2]s
  user: {token: test}
`, name, user)
}

// kubeconfigFiles points KUBECONFIG at a default file that holds a production cluster, and
// returns it with the path of a separate file that does not exist yet.
func kubeconfigFiles(t *testing.T) (string, string) {
	t.Helper()

	dir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)

	defaultPath := filepath.Join(dir, "default")
	require.NoError(t, os.WriteFile(defaultPath, kubeconfigFor("production", "admin"), 0o600))
	t.Setenv("KUBECONFIG", defaultPath)

	return defaultPath, filepath.Join(dir, "separate")
}

func provisionerWithKubeconfig(t *testing.T, path string) *k3dprovisioner.Provisioner {
	t.Helper()

	commands := runner.NewMockCommandRunner(t)
	commands.EXPECT().Run(mock.Anything, mock.Anything, mock.Anything).
		Return(runner.CommandResult{}, nil).Maybe()

	return k3dprovisioner.NewProvisioner(namedConfig("alpha"), "").
		WithKubeconfig(path).
		WithRunnerForTest(commands).
		WithListClustersRawForTest(func(context.Context) (string, error) {
			return twoClusterJSON, nil
		}).
		WithFetchKubeconfigForTest(func(_ context.Context, name string) ([]byte, error) {
			return kubeconfigFor("k3d-"+name, "admin@k3d-"+name), nil
		})
}

//nolint:paralleltest // sets KUBECONFIG
func TestCreateAndDeleteUseOnlyTheConfiguredKubeconfig(t *testing.T) {
	defaultPath, separatePath := kubeconfigFiles(t)
	before, err := os.ReadFile(defaultPath) //nolint:gosec // a test file
	require.NoError(t, err)

	prov := provisionerWithKubeconfig(t, separatePath)
	require.NoError(t, prov.Create(context.Background(), "alpha"))

	created, err := clientcmd.LoadFromFile(separatePath)
	require.NoError(t, err)
	assert.Equal(t, "k3d-alpha", created.CurrentContext)

	require.NoError(t, prov.Delete(context.Background(), "alpha"))

	deleted, err := clientcmd.LoadFromFile(separatePath)
	require.NoError(t, err)
	assert.Empty(t, deleted.Contexts)
	assert.Empty(t, deleted.Clusters)
	assert.Empty(t, deleted.AuthInfos)

	after, err := os.ReadFile(defaultPath) //nolint:gosec // a test file
	require.NoError(t, err)
	assert.Equal(t, string(before), string(after))
}

// The cluster is current in the default file, as every K3s cluster was before KSail wrote
// the configured file. Deleting it must not select the production cluster.
//
//nolint:paralleltest // sets KUBECONFIG
func TestDeleteNeverSelectsAnotherCluster(t *testing.T) {
	defaultPath, separatePath := kubeconfigFiles(t)
	require.NoError(t, provisionerWithKubeconfig(t, defaultPath).
		Create(context.Background(), "alpha"))

	require.NoError(t, provisionerWithKubeconfig(t, separatePath).
		Delete(context.Background(), "alpha"))

	config, err := clientcmd.LoadFromFile(defaultPath)
	require.NoError(t, err)
	assert.Empty(t, config.CurrentContext)
	assert.Contains(t, config.Contexts, "production")
	assert.NotContains(t, config.Contexts, "k3d-alpha")
}

//nolint:paralleltest // k3d's command builder changes package-level state
func TestCreateKeepsK3dAwayFromTheDefaultKubeconfig(t *testing.T) {
	var arguments []string

	commands := runner.NewMockCommandRunner(t)
	commands.EXPECT().Run(mock.Anything, mock.Anything, mock.Anything).
		Run(func(_ context.Context, _ *cobra.Command, args []string) { arguments = args }).
		Return(runner.CommandResult{}, nil)

	path := filepath.Join(t.TempDir(), "kubeconfig")
	require.NoError(t, provisionerWithKubeconfig(t, path).
		WithRunnerForTest(commands).
		Create(context.Background(), "alpha"))

	assert.Subset(t, arguments, []string{
		"--kubeconfig-update-default=false", "--kubeconfig-switch-context=false",
	})
}

//nolint:paralleltest // sets KUBECONFIG
func TestCreateReportsAKubeconfigItCannotRead(t *testing.T) {
	_, separatePath := kubeconfigFiles(t)

	err := provisionerWithKubeconfig(t, separatePath).
		WithFetchKubeconfigForTest(func(context.Context, string) ([]byte, error) {
			return nil, errRunnerBoom
		}).
		Create(context.Background(), "alpha")

	require.ErrorIs(t, err, errRunnerBoom)
	assert.NoFileExists(t, separatePath)
}

// k3d ends a create by logging a hint about a command KSail does not have. The command
// counts as finished there, and the hint is not shown.
func TestK3dUsageHintEndsTheCommandSuccessfully(t *testing.T) {
	t.Parallel()

	reached := false

	err := k3dprovisioner.NewProvisioner(nil, "").RunK3dSafelyForTest(func() error {
		k3dlogger.Log().Infoln("You can now use it like this:")

		reached = true

		return nil
	})

	require.NoError(t, err)
	assert.False(t, reached, "k3d must not go on to print the hint")
}
