package clusterprovisioner_test

import (
	"reflect"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	clusterprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster"
	"github.com/stretchr/testify/require"
)

// kubeconfigOf reads the path a provisioner was given. The field is private to the package of the
// distribution, and only a real cluster would show it from the outside.
func kubeconfigOf(t *testing.T, provisioner clusterprovisioner.Provisioner) string {
	t.Helper()

	field := reflect.ValueOf(provisioner).Elem().FieldByName("kubeconfig")
	require.True(t, field.IsValid(), "%T has no kubeconfig field", provisioner)

	return field.String()
}

// TestDockerProvisionersGetTheChosenKubeconfig covers the way from ksail.yaml or --kubeconfig to the
// provisioner, with a full config and with only a cluster name.
func TestDockerProvisionersGetTheChosenKubeconfig(t *testing.T) {
	t.Parallel()

	const chosen = "/project/kubeconfig"

	for _, distribution := range []v1alpha1.Distribution{
		v1alpha1.DistributionKWOK, v1alpha1.DistributionVCluster,
	} {
		t.Run(string(distribution), func(t *testing.T) {
			t.Parallel()

			cluster := &v1alpha1.Cluster{}
			cluster.Spec.Cluster.Distribution = distribution
			cluster.Spec.Cluster.Provider = v1alpha1.ProviderDocker
			cluster.Spec.Cluster.Connection.Kubeconfig = chosen

			factory := clusterprovisioner.DefaultFactory{
				DistributionConfig: &clusterprovisioner.DistributionConfig{
					KWOK:     &clusterprovisioner.KWOKConfig{Name: "demo"},
					VCluster: &clusterprovisioner.VClusterConfig{Name: "demo"},
				},
			}

			full, _, err := factory.Create(t.Context(), cluster)
			require.NoError(t, err)
			require.Equal(t, chosen, kubeconfigOf(t, full))

			minimal, err := clusterprovisioner.CreateMinimalProvisioner(
				distribution, "demo", chosen, v1alpha1.ProviderDocker,
			)
			require.NoError(t, err)
			require.Equal(t, chosen, kubeconfigOf(t, minimal))
		})
	}
}
