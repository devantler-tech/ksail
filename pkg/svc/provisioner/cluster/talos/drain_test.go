package talosprovisioner_test

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"

	talosprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/talos"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
)

// errDrainListBoom is a sentinel injected via a fake-clientset reactor to force a
// deterministic drain failure (the pod list errors) without a 10-minute hang.
var errDrainListBoom = errors.New("boom: list pods failed")

// defaultDrainTimeoutForTest mirrors the unexported defaultDrainTimeout constant.
const defaultDrainTimeoutForTest = 10 * time.Minute

func TestDrainTimeout_FallsBackToDefaultWhenUnset(t *testing.T) {
	t.Parallel()

	prov := talosprovisioner.NewProvisioner(nil, talosprovisioner.NewOptions())

	assert.Equal(t, defaultDrainTimeoutForTest, prov.DrainTimeoutForTest())
}

func TestDrainTimeout_UsesConfiguredValue(t *testing.T) {
	t.Parallel()

	opts := talosprovisioner.NewOptions().WithDrainTimeout(15 * time.Minute)
	prov := talosprovisioner.NewProvisioner(nil, opts)

	assert.Equal(t, 15*time.Minute, prov.DrainTimeoutForTest())
}

func TestWithDrainTimeout_IgnoresNonPositive(t *testing.T) {
	t.Parallel()

	opts := talosprovisioner.NewOptions().WithDrainTimeout(0).WithDrainTimeout(-time.Second)
	prov := talosprovisioner.NewProvisioner(nil, opts)

	// Non-positive overrides are ignored, so the provisioner still uses the default.
	assert.Equal(t, defaultDrainTimeoutForTest, prov.DrainTimeoutForTest())
}

func TestCordonAndDrain_Success_LeavesNodeCordoned(t *testing.T) {
	t.Parallel()

	node := &corev1.Node{Name: "node-ok"}
	clientset := fake.NewClientset(node)

	prov := talosprovisioner.NewProvisioner(nil, talosprovisioner.NewOptions()).
		WithLogWriter(io.Discard)

	ctx := context.Background()

	err := prov.CordonAndDrainForTest(ctx, clientset, "node-ok")
	require.NoError(t, err)

	got, getErr := clientset.CoreV1().Nodes().Get(ctx, "node-ok", metav1.GetOptions{})
	require.NoError(t, getErr)
	assert.True(t, got.Spec.Unschedulable,
		"a successful drain should leave the node cordoned for removal")
}

func TestCordonAndDrain_UncordonsOnDrainFailure(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name              string
		annotations       map[string]string
		initiallyCordoned bool
		wantCordoned      bool
	}{
		{name: "reopens a newly cordoned node"},
		{
			name:              "preserves an operator cordon",
			initiallyCordoned: true,
			wantCordoned:      true,
		},
		{
			name:              "clears the image upgrade cordon and marker",
			initiallyCordoned: true,
			annotations:       map[string]string{testImageUpgradeCordonAnnotation: "true"},
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			node := &corev1.Node{
				Name:        "node-fail",
				Annotations: testCase.annotations,
				Spec:        corev1.NodeSpec{Unschedulable: testCase.initiallyCordoned},
			}
			clientset := newDrainFailureClientset(node)

			prov := talosprovisioner.NewProvisioner(nil, talosprovisioner.NewOptions()).
				WithLogWriter(io.Discard)

			ctx := t.Context()

			err := prov.CordonAndDrainForTest(ctx, clientset, node.Name)
			require.ErrorIs(t, err, talosprovisioner.ErrDrainPodRetrieval)

			got, getErr := clientset.CoreV1().Nodes().Get(ctx, node.Name, metav1.GetOptions{})
			require.NoError(t, getErr)
			assert.Equal(t, testCase.wantCordoned, got.Spec.Unschedulable)
			assert.NotContains(t, got.Annotations, testImageUpgradeCordonAnnotation)
		})
	}
}

func newDrainFailureClientset(node *corev1.Node) *fake.Clientset {
	clientset := fake.NewClientset(node)
	clientset.PrependReactor("list", "pods",
		func(clienttesting.Action) (bool, runtime.Object, error) {
			return true, nil, errDrainListBoom
		})

	return clientset
}
