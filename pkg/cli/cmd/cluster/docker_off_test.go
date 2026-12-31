package cluster_test

import (
	"path/filepath"
	"runtime"
	"testing"

	v1alpha1 "github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/cli/cmd/cluster"
	"github.com/devantler-tech/ksail/v7/pkg/cli/setup/localregistry"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clustererr"
	docker "github.com/docker/docker/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func localContext(distribution v1alpha1.Distribution) *localregistry.Context {
	clusterCfg := &v1alpha1.Cluster{}
	clusterCfg.Spec.Cluster.Distribution = distribution
	clusterCfg.Spec.Cluster.Provider = v1alpha1.ProviderDocker

	return &localregistry.Context{ClusterCfg: clusterCfg}
}

// TestUpdateSaysThatDockerIsOff reproduces #9163: KWOK's tool lists no clusters when Docker is off,
// so update told the user to create a cluster that already exists.
//
//nolint:paralleltest // changes the environment and overrides the process-global provisioner factory.
func TestUpdateSaysThatDockerIsOff(t *testing.T) {
	t.Setenv("DOCKER_HOST", "unix:///no-docker/docker.sock")
	t.Setenv("DOCKER_CERT_PATH", "")
	t.Setenv("DOCKER_CONTEXT", "")
	t.Setenv("PATH", t.TempDir())

	for name, factory := range map[string]fakeFactory{
		"no cluster found":  {},
		"the lookup failed": {existsErr: errDockerUnreachable},
	} {
		t.Run(name, func(t *testing.T) {
			t.Cleanup(cluster.SetProvisionerFactoryForTests(factory))

			_, err := cluster.ExportCreateAndVerifyProvisioner(
				dockerHostTestCommand(t), localContext(v1alpha1.DistributionKWOK), "local",
			)

			assert.True(t, docker.IsErrConnectionFailed(err), "got: %v", err)
		})
	}
}

// KWOK can see a Docker context that is unavailable through the SDK's default socket.
//
//nolint:paralleltest // changes the environment and overrides the process-global provisioner factory.
func TestUpdateKeepsMissingClusterWhenDockerCLIResponds(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Docker CLI fixture requires a POSIX shell")
	}

	binDir := t.TempDir()
	writeExecutableFixture(t, filepath.Join(binDir, "docker"), `#!/bin/sh
[ "$DOCKER_CONTEXT" = ksail-test-context ] || exit 2
printf '27.1.1\n'
`)
	t.Setenv("PATH", binDir)
	t.Setenv("DOCKER_HOST", "unix:///no-docker/docker.sock")
	t.Setenv("DOCKER_CERT_PATH", "")
	t.Setenv("DOCKER_CONTEXT", "ksail-test-context")
	t.Cleanup(cluster.SetProvisionerFactoryForTests(fakeFactory{}))

	cmd := dockerHostTestCommand(t)
	ctx := localContext(v1alpha1.DistributionKWOK)
	_, err := cluster.ExportCreateAndVerifyProvisioner(cmd, ctx, "local")
	require.ErrorIs(t, err, clustererr.ErrClusterDoesNotExist)
	require.ErrorContains(t, err, `"local"`)
	assert.False(t, docker.IsErrConnectionFailed(err), "got: %v", err)

	err = cluster.ExportDockerOffOr(cmd, ctx.ClusterCfg, errCreateFailed)
	assert.True(t, docker.IsErrConnectionFailed(err), "got: %v", err)
	require.ErrorContains(t, err, errCreateFailed.Error())
}

// KWOK creates no registries through KSail first, so nothing else says that Docker is off.
func TestAFailureSaysThatDockerIsOff(t *testing.T) {
	t.Setenv("DOCKER_HOST", "unix:///no-docker/docker.sock")

	err := cluster.ExportDockerOffOr(
		dockerHostTestCommand(t),
		localContext(v1alpha1.DistributionKWOK).ClusterCfg,
		errCreateFailed,
	)

	assert.True(t, docker.IsErrConnectionFailed(err), "got: %v", err)
	assert.ErrorContains(t, err, errCreateFailed.Error())
}

// A cloud cluster does not use the local Docker, so its error stays as it is.
func TestAFailureInTheCloudKeepsItsReason(t *testing.T) {
	t.Setenv("DOCKER_HOST", "unix:///no-docker/docker.sock")

	clusterCfg := localContext(v1alpha1.DistributionTalos).ClusterCfg
	clusterCfg.Spec.Cluster.Provider = v1alpha1.ProviderHetzner

	err := cluster.ExportDockerOffOr(dockerHostTestCommand(t), clusterCfg, errCreateFailed)

	assert.Equal(t, errCreateFailed, err)
}

// A computer that never had a cluster has no ~/.kube directory. Update must get past that, so that
// it can say that the cluster does not exist.
func TestUpdateGuardAcceptsAMissingKubeconfigDirectory(t *testing.T) {
	t.Setenv("DOCKER_HOST", "unix:///no-docker/docker.sock")

	clusterCfg := localContext(v1alpha1.DistributionVanilla).ClusterCfg
	clusterCfg.Spec.Cluster.Connection.Kubeconfig = filepath.Join(t.TempDir(), "none", "config")

	err := cluster.ExportGuardUpdateTargetManaged(t.Context(), clusterCfg, "local", nil)

	require.NoError(t, err)
}
