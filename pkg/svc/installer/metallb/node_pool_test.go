package metallbinstaller_test

import (
	"testing"

	metallbinstaller "github.com/devantler-tech/ksail/v7/pkg/svc/installer/metallb"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

func node(name string, addresses ...corev1.NodeAddress) *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Status:     corev1.NodeStatus{Addresses: addresses},
	}
}

// MetalLB answers only on the nodes' own network (#9509).
func TestPoolComesFromTheNodesOwnNetwork(t *testing.T) {
	t.Parallel()

	pool, err := metallbinstaller.ExportNodeNetworkPool(t.Context(), fake.NewClientset(
		node(
			"worker",
			corev1.NodeAddress{Type: corev1.NodeInternalIP, Address: "10.5.3.12"},
		),
		node(
			"control-plane",
			corev1.NodeAddress{Type: corev1.NodeExternalIP, Address: "10.1.0.2"},
			corev1.NodeAddress{Type: corev1.NodeHostName, Address: "control-plane"},
			corev1.NodeAddress{Type: corev1.NodeInternalIP, Address: "fd00::2"},
			corev1.NodeAddress{Type: corev1.NodeInternalIP, Address: "10.5.3.2"},
		),
	))

	require.NoError(t, err)
	assert.Equal(t, "10.5.3.200-10.5.3.229", pool)
}

func TestPoolNeedsANodeAddress(t *testing.T) {
	t.Parallel()

	_, err := metallbinstaller.ExportNodeNetworkPool(t.Context(), fake.NewClientset(
		node("control-plane", corev1.NodeAddress{Type: corev1.NodeInternalIP, Address: "fd00::2"}),
	))

	require.ErrorContains(t, err, "no node has an internal IPv4 address")
}

// Addresses that somebody chose for the pool stay when KSail installs MetalLB again.
func TestPoolThatSomebodyChangedStays(t *testing.T) {
	t.Parallel()

	client := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
	client.PrependReactor("patch", "ipaddresspools",
		func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewConflict(
				schema.GroupResource{Group: "metallb.io", Resource: "ipaddresspools"},
				"default-pool",
				nil,
			)
		})

	installer, _ := newInstallerWithDefaults(t)

	require.NoError(t, metallbinstaller.ExportEnsureIPAddressPool(installer, t.Context(), client))
}
