package clusterprovisioner_test

import (
	"errors"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/runner"
	clusterprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clustererr"
	kindprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/kind"
	docker "github.com/docker/docker/client"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/kind/pkg/apis/config/v1alpha4"
)

var errDockerPS = errors.New("docker ps failed")

// With Docker stopped, KSail cannot know whether the cluster exists, so it must not say that the
// cluster was not found.
func TestMultiProvisionerSaysThatDockerCannotBeReached(t *testing.T) {
	t.Setenv("DOCKER_HOST", "unix:///no-docker/docker.sock")
	t.Setenv("HOME", t.TempDir())

	kindRunner := runner.NewMockCommandRunner(t)
	kindRunner.EXPECT().Run(mock.Anything, mock.Anything, mock.Anything).
		Return(runner.CommandResult{}, errDockerPS)
	t.Cleanup(clusterprovisioner.SetKindProvisionerFactory(
		func(config *v1alpha4.Cluster, path string) (*kindprovisioner.Provisioner, error) {
			return kindprovisioner.NewProvisionerWithRunner(config, path, nil, nil, kindRunner), nil
		},
	))

	provisioner := clusterprovisioner.NewMultiProvisioner("local")

	_, existsErr := provisioner.Exists(t.Context(), "local")

	for name, err := range map[string]error{
		"exists": existsErr,
		"start":  provisioner.Start(t.Context(), "local"),
		"stop":   provisioner.Stop(t.Context(), "local"),
		"delete": provisioner.Delete(t.Context(), "local"),
	} {
		require.Error(t, err, name)
		require.True(t, docker.IsErrConnectionFailed(err), "%s: %v", name, err)
		require.NotErrorIs(t, err, clustererr.ErrClusterNotFoundInDistributions, name)
	}
}
