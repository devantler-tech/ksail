package cluster_test

import (
	"io"
	"path/filepath"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/cli/cmd/cluster"
	"github.com/devantler-tech/ksail/v7/pkg/cli/ui/errorhandler"
	"github.com/stretchr/testify/require"
)

func TestInfoSaysWhatToDoWhenDockerIsNotRunning(t *testing.T) {
	t.Setenv("DOCKER_HOST", "unix:///no-docker/docker.sock")
	t.Setenv("KUBECONFIG", filepath.Join(t.TempDir(), "none"))
	t.Chdir(t.TempDir())

	cmd := cluster.NewInfoCmd()
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{"--name", "local", "--provider", "Docker"})

	err := errorhandler.NewExecutor().Execute(cmd)

	require.ErrorContains(
		t,
		err,
		"Cannot connect to the Docker daemon at unix:///no-docker/docker.sock",
	)
	require.ErrorContains(t, err, "Start Docker.")
	require.ErrorContains(t, err, `look up cluster "local"`)
}
