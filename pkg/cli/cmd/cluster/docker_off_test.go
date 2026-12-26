package cluster_test

import (
	"path/filepath"
	"testing"

	v1alpha1 "github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/cli/cmd/cluster"
	"github.com/devantler-tech/ksail/v7/pkg/cli/setup/localregistry"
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
//nolint:paralleltest // sets DOCKER_HOST and overrides the process-global provisioner factory.
func TestUpdateSaysThatDockerIsOff(t *testing.T) {
	t.Setenv("DOCKER_HOST", "unix:///no-docker/docker.sock")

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

// KWOK creates no registries through KSail first, so nothing else says that Docker is off.
//
//nolint:paralleltest // sets DOCKER_HOST.
func TestAFailureSaysThatDockerIsOff(t *testing.T) {
	t.Setenv("DOCKER_HOST", "unix:///no-docker/docker.sock")

	err := cluster.ExportDockerOffOr(
		dockerHostTestCommand(t), localContext(v1alpha1.DistributionKWOK).ClusterCfg, errCreateFailed,
	)

	assert.True(t, docker.IsErrConnectionFailed(err), "got: %v", err)
	assert.ErrorContains(t, err, errCreateFailed.Error())
}

// A cloud cluster does not use the local Docker, so its error stays as it is.
//
//nolint:paralleltest // sets DOCKER_HOST.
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

	require.NoError(t, cluster.ExportGuardUpdateTargetManaged(t.Context(), clusterCfg, "local", nil))
}
