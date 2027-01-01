package cluster_test

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/cli/cmd/cluster"
	talosprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/talos"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

type nestedTalosRecreation struct {
	*talosprovisioner.KubernetesProvisioner
	deleted bool
}

func (p *nestedTalosRecreation) Delete(context.Context, string) error {
	p.deleted = true

	return errStopAfterDelete
}

//nolint:paralleltest // Overrides the process-global provisioner factory.
func TestRecreateKeepsNestedTalosWhenEligibleHostKernelsAreTooOld(t *testing.T) {
	ctx := localTalosContext()
	ctx.ClusterCfg.Spec.Cluster.Provider = v1alpha1.ProviderKubernetes
	ctx.ClusterCfg.Spec.Cluster.Talos.Version = "v1.14.9"

	client := fake.NewClientset(&corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "host"},
		Status: corev1.NodeStatus{NodeInfo: corev1.NodeSystemInfo{
			KernelVersion: "6.8.0-generic", OperatingSystem: "linux",
		}},
	})
	image := talosprovisioner.NodeImage(ctx.ClusterCfg.Spec.Cluster.Talos.Version)
	inner := talosprovisioner.NewProvisioner(nil, talosprovisioner.NewOptions().WithTalosImage(image))
	nested, err := talosprovisioner.NewKubernetesProvisioner(
		talosprovisioner.KubernetesProvisionerConfig{
			InnerProvisioner: inner,
			HostClientset:    client,
			KubeconfigPath:   filepath.Join(t.TempDir(), "kubeconfig"),
		},
	)
	require.NoError(t, err)

	provisioner := &nestedTalosRecreation{KubernetesProvisioner: nested}
	t.Cleanup(cluster.SetProvisionerFactoryForTests(provisionerFactory{provisioner}))

	err = cluster.ExportExecuteRecreateFlow(dockerHostTestCommand(t), ctx, "local")

	require.ErrorIs(t, err, talosprovisioner.ErrDockerHostKernelTooOld)
	assert.False(t, provisioner.deleted)
	actions := client.Actions()
	require.Len(t, actions, 1)
	assert.True(t, actions[0].Matches("list", "nodes"))
}
