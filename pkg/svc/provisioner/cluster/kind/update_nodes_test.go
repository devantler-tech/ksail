package kindprovisioner_test

import (
	"path/filepath"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provider"
	kubernetesprovider "github.com/devantler-tech/ksail/v7/pkg/svc/provider/kubernetes"
	kindprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/kind"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes/fake"
	"sigs.k8s.io/kind/pkg/apis/config/v1alpha4"
)

const (
	controlPlane = string(v1alpha4.ControlPlaneRole)
	worker       = string(v1alpha4.WorkerRole)
)

// configuredNodes returns a Kind config with a node for each role.
func configuredNodes(roles ...string) *v1alpha4.Cluster {
	config := &v1alpha4.Cluster{Name: "dev"}
	for _, role := range roles {
		config.Nodes = append(config.Nodes, v1alpha4.Node{Role: v1alpha4.NodeRole(role)})
	}

	return config
}

// runningNodes returns a provider whose cluster has a node for each role.
func runningNodes(roles ...string) *provider.MockProvider {
	nodes := make([]provider.NodeInfo, 0, len(roles))
	for _, role := range roles {
		nodes = append(nodes, provider.NodeInfo{Role: role})
	}

	infra := provider.NewMockProvider()
	infra.On("ListNodes", mock.Anything, "dev").Return(nodes, nil)

	return infra
}

// TestProvisioner_DiffConfig_NodeCounts reproduces #9326: a node added to kind.yaml was ignored. A
// difference must never ask for a new cluster: "cluster create --workers" is saved in no file, so a plain
// "cluster update --yes" would delete that cluster's data.
func TestProvisioner_DiffConfig_NodeCounts(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		configured []string
		running    []string
		want       string // the start of the notice, empty for none
	}{
		"same nodes": {
			configured: []string{controlPlane, worker},
			running:    []string{worker, controlPlane},
		},
		"no nodes in the config is one control plane": {running: []string{controlPlane}},
		"a node without a role is a control plane": {
			configured: []string{""}, running: []string{controlPlane},
		},
		"worker added": {
			configured: []string{controlPlane, worker},
			running:    []string{controlPlane},
			want: "the cluster has 1 control plane and 0 workers, " +
				"but the project asks for 1 control plane and 1 worker.",
		},
		"workers from create --workers": {
			running: []string{controlPlane, worker, worker},
			want: "the cluster has 1 control plane and 2 workers, " +
				"but the project asks for 1 control plane and 0 workers.",
		},
		"both changed": {
			configured: []string{controlPlane, controlPlane, controlPlane, worker},
			running:    []string{controlPlane},
			want: "the cluster has 1 control plane and 0 workers, " +
				"but the project asks for 3 control planes and 1 worker.",
		},
		"no cluster to compare with": {configured: []string{controlPlane, worker}},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			provisioner := kindprovisioner.NewProvisioner(
				configuredNodes(test.configured...), "", nil, runningNodes(test.running...),
			)

			result, err := provisioner.DiffConfig(
				t.Context(), "", &v1alpha1.ClusterSpec{}, &v1alpha1.ClusterSpec{},
			)
			require.NoError(t, err)
			assert.Empty(t, result.AllChanges())

			if test.want == "" {
				assert.Empty(t, result.Notices)

				return
			}

			require.Len(t, result.Notices, 1)
			assert.Contains(t, result.Notices[0], test.want)
		})
	}
}

// Without the list of nodes, update goes on, but neither update nor diff may say that nothing differs.
func TestProvisioner_DiffConfig_NodeListFails(t *testing.T) {
	t.Parallel()

	infra := provider.NewMockProvider()
	infra.On("ListNodes", mock.Anything, "dev").Return(nil, provider.ErrProviderUnavailable)

	result, err := kindprovisioner.NewProvisioner(configuredNodes(), "", nil, infra).DiffConfig(
		t.Context(), "dev", &v1alpha1.ClusterSpec{}, &v1alpha1.ClusterSpec{},
	)
	require.NoError(t, err)
	assert.Empty(t, result.AllChanges())
	require.Len(t, result.Notices, 1)
	assert.Contains(t, result.Notices[0], provider.ErrProviderUnavailable.Error())
}

// A nested cluster runs in one pod that is labelled as a control plane, so its nodes are not known.
func TestKubernetesProvisioner_DiffConfig_DoesNotCountThePodAsNodes(t *testing.T) {
	t.Parallel()

	host, err := kubernetesprovider.NewProvider(fake.NewClientset(&corev1.Pod{
		Name:      "dind",
		Namespace: kubernetesprovider.NamespaceName("dev"),
		Labels: kubernetesprovider.NodeLabels(
			"dev", kubernetesprovider.RoleControlPlane, "Vanilla",
		),
	}), v1alpha1.OptionsKubernetes{})
	require.NoError(t, err)

	nodes, err := host.ListNodes(t.Context(), "dev")
	require.NoError(t, err)
	require.Len(t, nodes, 1)
	require.Equal(t, controlPlane, nodes[0].Role)

	provisioner, err := kindprovisioner.NewKubernetesProvisioner(
		kindprovisioner.KubernetesProvisionerConfig{
			K8sProvider:    host,
			KubeconfigPath: filepath.Join(t.TempDir(), "config"),
			KindConfig:     configuredNodes(controlPlane, worker),
		},
	)
	require.NoError(t, err)

	result, err := provisioner.DiffConfig(
		t.Context(), "dev", &v1alpha1.ClusterSpec{}, &v1alpha1.ClusterSpec{},
	)
	require.NoError(t, err)
	assert.Empty(t, result.Notices)

	observed, err := provisioner.ObserveNodes(t.Context(), "dev", &v1alpha1.ClusterSpec{})
	require.NoError(t, err)
	assert.Nil(t, observed)
}
