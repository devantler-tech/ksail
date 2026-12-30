package clusterprovisioner_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	clusterprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/kind/pkg/apis/config/v1alpha4"
)

const hostKubeconfig = `apiVersion: v1
kind: Config
current-context: host
clusters:
  - name: host
    cluster:
      server: https://127.0.0.1:6443
contexts:
  - name: host
    context:
      cluster: host
      user: host
users:
  - name: host
    user: {}
`

// TestCreateProvisioner_NestedKindNetworks reproduces #9544: a nested Vanilla cluster kept Kind's own
// ranges, which most host clusters use too, and stopped answering when its first pod started.
func TestCreateProvisioner_NestedKindNetworks(t *testing.T) {
	t.Parallel()

	kindRanges := v1alpha4.Networking{PodSubnet: "10.244.0.0/16", ServiceSubnet: "10.96.0.0/16"}
	dualStack := v1alpha4.Networking{
		IPFamily:  v1alpha4.DualStackFamily,
		PodSubnet: "10.80.0.0/16,fd00:10:80::/56",
	}

	for name, testCase := range map[string]struct {
		provider      v1alpha1.Provider
		networking    v1alpha4.Networking
		options       v1alpha1.OptionsKubernetes
		podSubnet     string
		serviceSubnet string
	}{
		"nested by default": {
			provider: v1alpha1.ProviderKubernetes, networking: kindRanges,
			podSubnet: "10.64.0.0/16", serviceSubnet: "10.128.0.0/16",
		},
		"nested with chosen ranges": {
			provider: v1alpha1.ProviderKubernetes, networking: kindRanges,
			options: v1alpha1.OptionsKubernetes{
				PodCIDR: "10.72.0.0/16", ServiceCIDR: "10.136.0.0/16",
			},
			podSubnet: "10.72.0.0/16", serviceSubnet: "10.136.0.0/16",
		},
		"nested and dual stack": {
			provider: v1alpha1.ProviderKubernetes, networking: dualStack,
			podSubnet: dualStack.PodSubnet,
		},
		"on Docker": {
			provider: v1alpha1.ProviderDocker, networking: kindRanges,
			podSubnet: kindRanges.PodSubnet, serviceSubnet: kindRanges.ServiceSubnet,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			kindConfig := createKindConfig(
				t,
				testCase.provider,
				testCase.networking,
				testCase.options,
			)
			assert.Equal(t, testCase.podSubnet, kindConfig.Networking.PodSubnet)
			assert.Equal(t, testCase.serviceSubnet, kindConfig.Networking.ServiceSubnet)
		})
	}
}

// createKindConfig returns the Kind config that the factory hands to the provisioner.
func createKindConfig(
	t *testing.T,
	provider v1alpha1.Provider,
	networking v1alpha4.Networking,
	options v1alpha1.OptionsKubernetes,
) *v1alpha4.Cluster {
	t.Helper()

	kubeconfig := filepath.Join(t.TempDir(), "kubeconfig")
	require.NoError(t, os.WriteFile(kubeconfig, []byte(hostKubeconfig), 0o600))

	cluster := &v1alpha1.Cluster{}
	cluster.Spec.Cluster.Distribution = v1alpha1.DistributionVanilla
	cluster.Spec.Cluster.Provider = provider
	cluster.Spec.Cluster.Connection.Kubeconfig = kubeconfig
	cluster.Spec.Provider.Kubernetes = options
	cluster.Spec.Provider.Kubernetes.Kubeconfig = kubeconfig

	factory := clusterprovisioner.DefaultFactory{
		DistributionConfig: &clusterprovisioner.DistributionConfig{
			Kind: &v1alpha4.Cluster{Name: "nested", Networking: networking},
		},
	}

	_, config, err := factory.Create(t.Context(), cluster)
	require.NoError(t, err)

	kindConfig, ok := config.(*v1alpha4.Cluster)
	require.True(t, ok)

	return kindConfig
}
