package talosprovisioner_test

import (
	"bytes"
	"errors"
	"path/filepath"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	kubernetesprovider "github.com/devantler-tech/ksail/v7/pkg/svc/provider/kubernetes"
	talosprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/talos"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

const nestedKernelCluster = "kernel-check"

var errHostNodeReadDenied = errors.New("node access is denied")

func hostKernelNode(name, kernel string) *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Status: corev1.NodeStatus{NodeInfo: corev1.NodeSystemInfo{
			KernelVersion: kernel, OperatingSystem: "linux",
		}},
	}
}

func nestedKernelProvisioner(
	t *testing.T, client *fake.Clientset, tag string,
) (*talosprovisioner.KubernetesProvisioner, *bytes.Buffer) {
	t.Helper()

	provider, err := kubernetesprovider.NewProvider(client, v1alpha1.OptionsKubernetes{})
	require.NoError(t, err)

	var log bytes.Buffer

	options := talosprovisioner.NewOptions().WithTalosImage(talosprovisioner.NodeImage(tag))
	provisioner, err := talosprovisioner.NewKubernetesProvisioner(
		talosprovisioner.KubernetesProvisionerConfig{
			InnerProvisioner: talosprovisioner.NewProvisioner(nil, options).WithLogWriter(&log),
			K8sProvider:      provider,
			HostClientset:    client,
			ClusterName:      nestedKernelCluster,
			Distribution:     string(v1alpha1.DistributionTalos),
			KubeconfigPath:   filepath.Join(t.TempDir(), "kubeconfig"),
		},
	)
	require.NoError(t, err)

	return provisioner, &log
}

func TestNestedTalosChecksEligibleHostKernels(t *testing.T) {
	t.Parallel()

	cordoned := hostKernelNode("cordoned", "6.15.0")
	cordoned.Spec.Unschedulable = true
	tainted := hostKernelNode("tainted", "6.15.0")
	tainted.Spec.Taints = []corev1.Taint{{Key: "dedicated", Effect: corev1.TaintEffectNoSchedule}}
	windows := hostKernelNode("windows", "10.0.0")
	windows.Status.NodeInfo.OperatingSystem = "windows"

	for name, test := range map[string]struct {
		other  *corev1.Node
		refuse bool
		warn   bool
	}{
		"all known eligible kernels too old": {refuse: true},
		"compatible Linux node":              {other: hostKernelNode("new", "6.15.0-generic")},
		"unknown kernel":                     {other: hostKernelNode("unknown", ""), warn: true},
		"cordoned node":                      {other: cordoned, refuse: true},
		"dedicated node":                     {other: tainted, refuse: true},
		"Windows node":                       {other: windows, refuse: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			nodes := []runtime.Object{hostKernelNode("old", "6.8.0-generic")}
			if test.other != nil {
				nodes = append(nodes, test.other)
			}

			client := fake.NewClientset(nodes...)
			provisioner, output := nestedKernelProvisioner(t, client, "v1.14.9")

			err := provisioner.CheckCreate(t.Context())
			if test.refuse {
				require.ErrorIs(t, err, talosprovisioner.ErrDockerHostKernelTooOld)
			} else {
				require.NoError(t, err)
			}

			if test.warn {
				assert.Contains(t, output.String(), "checking the DinD Docker host after scheduling")
			} else {
				assert.Empty(t, output.String())
			}
		})
	}
}

func TestNestedTalosKernelPreflightContinuesWithoutNodeAccess(t *testing.T) {
	t.Parallel()

	client := fake.NewClientset()
	client.PrependReactor("list", "nodes", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(
			schema.GroupResource{Resource: "nodes"}, "", errHostNodeReadDenied,
		)
	})
	provisioner, output := nestedKernelProvisioner(t, client, "v1.14.9")

	require.NoError(t, provisioner.CheckCreate(t.Context()))
	assert.Contains(t, output.String(), "checking the DinD Docker host after scheduling")
	assert.Contains(t, output.String(), errHostNodeReadDenied.Error())
}

func TestNestedTalosLegacyImageNeedsNoHostKernelPreflight(t *testing.T) {
	t.Parallel()

	client := fake.NewClientset(hostKernelNode("old", "6.8.0-generic"))
	provisioner, output := nestedKernelProvisioner(t, client, "v1.13.10")

	require.NoError(t, provisioner.CheckCreate(t.Context()))
	assert.Empty(t, client.Actions())
	assert.Empty(t, output.String())
}

func TestNestedTalosCreateRefusesOldKernelBeforeMutatingHost(t *testing.T) {
	t.Parallel()

	client := fake.NewClientset(hostKernelNode("old", "6.8.0-generic"))
	provisioner, _ := nestedKernelProvisioner(t, client, "v1.14.9")

	err := provisioner.Create(t.Context(), nestedKernelCluster)

	require.ErrorIs(t, err, talosprovisioner.ErrDockerHostKernelTooOld)
	actions := client.Actions()
	require.Len(t, actions, 2)
	assert.True(t, actions[0].Matches("get", "pods"))
	assert.True(t, actions[1].Matches("list", "nodes"))
}

func TestNestedTalosCreateChecksTheNodeOfAReusedPod(t *testing.T) {
	t.Parallel()

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      kubernetesprovider.DinDPodName,
			Namespace: kubernetesprovider.NamespaceName(nestedKernelCluster),
		},
		Spec: corev1.PodSpec{NodeName: "old"},
	}
	client := fake.NewClientset(pod,
		hostKernelNode("old", "6.8.0-generic"), hostKernelNode("new", "6.15.0-generic"))
	provisioner, _ := nestedKernelProvisioner(t, client, "v1.14.9")

	// A replacement may land on the compatible node, but Create reuses the existing pod.
	require.NoError(t, provisioner.CheckCreate(t.Context()))
	client.ClearActions()

	err := provisioner.Create(t.Context(), nestedKernelCluster)

	require.ErrorIs(t, err, talosprovisioner.ErrDockerHostKernelTooOld)
	require.ErrorContains(t, err, `node "old"`)
	actions := client.Actions()
	require.Len(t, actions, 2)
	assert.True(t, actions[0].Matches("get", "pods"))
	assert.True(t, actions[1].Matches("get", "nodes"))
}
