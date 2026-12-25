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
func TestCheckClusterIsNew(t *testing.T) {
	tests := []struct {
		name         string
		distribution v1alpha1.Distribution
		provider     v1alpha1.Provider
		factory      fakeFactory
		wantErr      bool
	}{
		{
			"Vanilla exists",
			v1alpha1.DistributionVanilla,
			v1alpha1.ProviderDocker,
			fakeFactory{exists: true},
			true,
		},
		{
			"K3s exists",
			v1alpha1.DistributionK3s,
			v1alpha1.ProviderDocker,
			fakeFactory{exists: true},
			true,
		},
		{
			"Talos exists",
			v1alpha1.DistributionTalos,
			v1alpha1.ProviderDocker,
			fakeFactory{exists: true},
			true,
		},
		{
			"VCluster exists",
			v1alpha1.DistributionVCluster,
			v1alpha1.ProviderDocker,
			fakeFactory{exists: true},
			true,
		},
		{
			"Vanilla is new",
			v1alpha1.DistributionVanilla,
			v1alpha1.ProviderDocker,
			fakeFactory{},
			false,
		},
		{
			"KWOK accepts it",
			v1alpha1.DistributionKWOK,
			v1alpha1.ProviderDocker,
			fakeFactory{exists: true},
			false,
		},
		{
			"nested cluster continues",
			v1alpha1.DistributionVanilla, v1alpha1.ProviderKubernetes,
			fakeFactory{exists: true},
			false,
		},
		{
			"Docker cannot answer",
			v1alpha1.DistributionVanilla, v1alpha1.ProviderDocker,
			fakeFactory{existsErr: errDockerUnreachable},
			false,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Cleanup(cluster.SetProvisionerFactoryForTests(test.factory))

			clusterCfg := &v1alpha1.Cluster{}
			clusterCfg.Spec.Cluster.Distribution = test.distribution
			clusterCfg.Spec.Cluster.Provider = test.provider

			err := cluster.ExportCheckClusterIsNew(
				t.Context(), &localregistry.Context{ClusterCfg: clusterCfg}, "local",
			)

			if test.wantErr {
				require.ErrorIs(t, err, clustererr.ErrClusterExists)
				assert.ErrorContains(t, err, `"local"`)
			} else {
				require.NoError(t, err)
			}
		})
	}
}
