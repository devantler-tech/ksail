package cluster_test

import (
	"bytes"
	"errors"
	"testing"

	v1alpha1 "github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/cli/cmd/cluster"
	"github.com/devantler-tech/ksail/v7/pkg/cli/setup/localregistry"
	dockerclient "github.com/devantler-tech/ksail/v7/pkg/client/docker"
	k3dv1alpha5 "github.com/k3d-io/k3d/v5/pkg/config/v1alpha5"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/kind/pkg/apis/config/v1alpha4"
)

var errDockerStopped = errors.New("docker stopped")

// TestRecreationShowsTheImageBeforeDeleting reproduces #9309: when an update stops around the
// deletion, its output must tell which image the cluster ran. Docker fails here before the delete.
//
//nolint:paralleltest // overrides the process-global provisioner factory and Docker invoker.
func TestRecreationShowsTheImageBeforeDeleting(t *testing.T) {
	t.Cleanup(cluster.SetProvisionerFactoryForTests(fakeFactory{exists: true}))
	t.Cleanup(cluster.SetDockerClientInvokerForTests(
		func(*cobra.Command, func(dockerclient.Client) error) error { return errDockerStopped },
	))

	kind := &v1alpha4.Cluster{Nodes: []v1alpha4.Node{{Image: "kindest/node:v1.36.4@sha256:abc"}}}
	k3d := &k3dv1alpha5.SimpleConfig{Image: "rancher/k3s:v1.36.4-k3s1"}

	for distribution, want := range map[v1alpha1.Distribution][]string{
		v1alpha1.DistributionVanilla: {"image kindest/node:v1.36.4. ", "kind.yaml"},
		v1alpha1.DistributionK3s:     {"image rancher/k3s:v1.36.4-k3s1. ", "k3d.yaml"},
	} {
		clusterCfg := &v1alpha1.Cluster{}
		clusterCfg.Spec.Cluster.Distribution = distribution
		clusterCfg.Spec.Cluster.Provider = v1alpha1.ProviderDocker

		var out bytes.Buffer

		cmd := dockerHostTestCommand(t)
		cmd.SetOut(&out)

		err := cluster.ExportDeleteForRecreation(cmd, &localregistry.Context{
			ClusterCfg: clusterCfg, KindConfig: kind, K3dConfig: k3d,
		}, "local")

		require.ErrorIs(t, err, errDockerStopped)
		assert.NotContains(t, out.String(), "deleting existing cluster")

		for _, text := range want {
			assert.Contains(t, out.String(), text)
		}
	}
}
