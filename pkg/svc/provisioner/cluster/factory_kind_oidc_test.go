package clusterprovisioner_test

import (
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	clusterprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/kind/pkg/apis/config/v1alpha4"
)

// oidcCluster returns a Vanilla cluster that trusts an OIDC provider.
func oidcCluster(provider v1alpha1.Provider) *v1alpha1.Cluster {
	cluster := &v1alpha1.Cluster{}
	cluster.Spec.Cluster.Distribution = v1alpha1.DistributionVanilla
	cluster.Spec.Cluster.Provider = provider
	cluster.Spec.Cluster.ControlPlanes = 1
	cluster.Spec.Cluster.Workers = 1
	cluster.Spec.Cluster.OIDC = v1alpha1.OIDCSpec{
		IssuerURL: "https://dex.example.com", ClientID: "kubectl",
	}

	return cluster
}

// TestCreateProvisioner_KindOIDC reproduces #9547: with the issuer only in ksail.yaml, the API server
// was never told about it and refused every sign-in.
func TestCreateProvisioner_KindOIDC(t *testing.T) {
	t.Parallel()

	factory := clusterprovisioner.DefaultFactory{
		DistributionConfig: &clusterprovisioner.DistributionConfig{
			Kind: &v1alpha4.Cluster{Name: "demo"},
		},
	}

	// A second command in the same process must not add the settings again.
	for range 2 {
		_, config, err := factory.Create(t.Context(), oidcCluster(v1alpha1.ProviderDocker))
		require.NoError(t, err)

		kindConfig, ok := config.(*v1alpha4.Cluster)
		require.True(t, ok)
		require.Len(t, kindConfig.Nodes, 2)
		require.Len(t, kindConfig.Nodes[0].KubeadmConfigPatches, 1)
		assert.Contains(t, kindConfig.Nodes[0].KubeadmConfigPatches[0], "https://dex.example.com")
		assert.Empty(t, kindConfig.Nodes[1].KubeadmConfigPatches, "a worker runs no API server")
	}
}

// TestCreateProvisioner_NestedKindRefusesOIDCCAFile checks that a nested cluster says that it can't
// read the certificate, and doesn't start an API server that fails on it.
func TestCreateProvisioner_NestedKindRefusesOIDCCAFile(t *testing.T) {
	t.Parallel()

	cluster := oidcCluster(v1alpha1.ProviderKubernetes)
	cluster.Spec.Cluster.OIDC.CAFile = "ca.crt"

	factory := clusterprovisioner.DefaultFactory{
		DistributionConfig: &clusterprovisioner.DistributionConfig{
			Kind: &v1alpha4.Cluster{Name: "demo"},
		},
	}

	_, _, err := factory.Create(t.Context(), cluster)
	require.ErrorIs(t, err, clusterprovisioner.ErrNestedOIDCCAFile)
}
