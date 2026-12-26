package cluster_test

import (
	"errors"
	"io"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/cli/cmd/cluster"
	"github.com/devantler-tech/ksail/v7/pkg/cli/setup/localregistry"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clustererr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var errDockerUnreachable = errors.New("docker unreachable")

//nolint:paralleltest // uses t.Chdir and overrides the process-global provisioner factory.
func TestCreateStopsBeforeItTouchesAnExistingCluster(t *testing.T) {
	workingDir := t.TempDir()
	t.Chdir(workingDir)
	writeTestConfigFiles(t, workingDir)

	created := ""
	t.Cleanup(cluster.SetProvisionerFactoryForTests(
		fakeFactory{createName: &created, exists: true},
	))

	cmd := cluster.NewCreateCmd()
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	cmd.SetContext(t.Context())
	cmd.SetArgs([]string{})

	err := cmd.Execute()

	require.ErrorIs(t, err, clustererr.ErrClusterExists)
	require.ErrorContains(t, err, "ksail cluster update")
	require.ErrorContains(t, err, "ksail cluster delete")
	assert.Empty(t, created, "the existing cluster must not be created again")
}

//nolint:paralleltest // overrides the process-global provisioner factory.
func TestCheckClusterIsNewRefusesAnExistingCluster(t *testing.T) {
	for _, distribution := range []v1alpha1.Distribution{
		v1alpha1.DistributionVanilla, v1alpha1.DistributionK3s,
		v1alpha1.DistributionTalos,
	} {
		t.Run(string(distribution), func(t *testing.T) {
			err := checkNewCluster(
				t, distribution, v1alpha1.ProviderDocker, fakeFactory{exists: true},
			)

			require.ErrorIs(t, err, clustererr.ErrClusterExists)
			require.ErrorContains(t, err, `"local"`)
		})
	}
}

//nolint:paralleltest // overrides the process-global provisioner factory.
func TestCheckClusterIsNewLetsTheCreationGoOn(t *testing.T) {
	tests := map[string]struct {
		distribution v1alpha1.Distribution
		provider     v1alpha1.Provider
		factory      fakeFactory
	}{
		"new cluster": {v1alpha1.DistributionVanilla, v1alpha1.ProviderDocker, fakeFactory{}},
		"KWOK accepts an existing cluster": {
			v1alpha1.DistributionKWOK, v1alpha1.ProviderDocker, fakeFactory{exists: true},
		},
		"vCluster checks for itself": {
			v1alpha1.DistributionVCluster, v1alpha1.ProviderDocker, fakeFactory{exists: true},
		},
		"nested cluster": {
			v1alpha1.DistributionVanilla, v1alpha1.ProviderKubernetes, fakeFactory{exists: true},
		},
		"Docker cannot answer": {
			v1alpha1.DistributionVanilla, v1alpha1.ProviderDocker,
			fakeFactory{existsErr: errDockerUnreachable},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			require.NoError(t, checkNewCluster(t, test.distribution, test.provider, test.factory))
		})
	}
}

func checkNewCluster(
	t *testing.T,
	distribution v1alpha1.Distribution,
	provider v1alpha1.Provider,
	factory fakeFactory,
) error {
	t.Helper()
	t.Cleanup(cluster.SetProvisionerFactoryForTests(factory))

	clusterCfg := &v1alpha1.Cluster{}
	clusterCfg.Spec.Cluster.Distribution = distribution
	clusterCfg.Spec.Cluster.Provider = provider

	//nolint:wrapcheck // the tests compare the error as the command returns it.
	return cluster.ExportCheckClusterIsNew(
		t.Context(), &localregistry.Context{ClusterCfg: clusterCfg}, "local",
	)
}
