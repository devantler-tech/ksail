package k3dprovisioner_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	k3dprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/k3d"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
)

const removedAgent = "k3d-dev-agent-1"

var errAgentRemoval = errors.New("boom")

func agentWithPod() *fake.Clientset {
	clientset := fake.NewClientset(
		&corev1.Node{Name: removedAgent},
		&corev1.Pod{
			Name: "app", Namespace: "default",
			Spec: corev1.PodSpec{NodeName: removedAgent},
		},
	)
	// A drain asks the API server first whether it can evict pods. This one can only delete them.
	clientset.Resources = []*metav1.APIResourceList{{GroupVersion: "v1"}}

	return clientset
}

func requireNoNode(t *testing.T, clientset *fake.Clientset) {
	t.Helper()

	_, err := clientset.CoreV1().Nodes().Get(t.Context(), removedAgent, metav1.GetOptions{})
	require.True(t, apierrors.IsNotFound(err), "the Kubernetes node must be gone, got: %v", err)
}

// The pods must have left the worker before its container goes, and no dead node may stay behind.
func TestProvisioner_RemoveAgentNode_DrainsThenDeletesNode(t *testing.T) {
	t.Parallel()

	clientset := agentWithPod()
	deleted := ""

	err := k3dprovisioner.NewProvisioner(nil, "").RemoveAgentNodeForTest(
		t.Context(), clientset,
		func(ctx context.Context, nodeName string) error {
			deleted = nodeName

			node, err := clientset.CoreV1().Nodes().Get(ctx, nodeName, metav1.GetOptions{})
			require.NoError(t, err)
			assert.True(t, node.Spec.Unschedulable, "no new pod may start on the worker")

			pods, err := clientset.CoreV1().Pods("").List(ctx, metav1.ListOptions{})
			require.NoError(t, err)
			assert.Empty(t, pods.Items, "the worker must be drained first")

			return nil
		},
		removedAgent, false,
	)
	require.NoError(t, err)
	assert.Equal(t, removedAgent, deleted)
	requireNoNode(t, clientset)
}

// A worker that never joined the cluster has nothing to drain, but its container must still go.
func TestProvisioner_RemoveAgentNode_NeverJoined(t *testing.T) {
	t.Parallel()

	clientset := fake.NewClientset()
	calls := 0

	err := k3dprovisioner.NewProvisioner(nil, "").RemoveAgentNodeForTest(
		t.Context(), clientset,
		func(context.Context, string) error {
			calls++

			return nil
		},
		removedAgent, false,
	)
	require.NoError(t, err)
	assert.Equal(t, 1, calls)
	requireNoNode(t, clientset)
}

// A worker that cannot be drained keeps its container and takes new pods again.
func TestProvisioner_RemoveAgentNode_DrainFails(t *testing.T) {
	t.Parallel()

	for _, force := range []bool{false, true} {
		clientset := agentWithPod()
		clientset.PrependReactor(
			"list", "pods",
			func(clienttesting.Action) (bool, runtime.Object, error) {
				return true, nil, errAgentRemoval
			},
		)

		err := k3dprovisioner.NewProvisioner(nil, "").RemoveAgentNodeForTest(
			t.Context(), clientset,
			func(context.Context, string) error {
				t.Error("the container of an undrained worker must stay")

				return nil
			},
			removedAgent, force,
		)
		require.ErrorContains(t, err, errAgentRemoval.Error())
		assert.Equal(t, !force, strings.Contains(err.Error(), "--force-drain"))

		node, err := clientset.CoreV1().
			Nodes().
			Get(t.Context(), removedAgent, metav1.GetOptions{})
		require.NoError(t, err)
		assert.False(t, node.Spec.Unschedulable)
	}
}

// When the container cannot be deleted, the worker still runs, so its Kubernetes node must stay and
// take new pods again.
func TestProvisioner_RemoveAgentNode_ContainerStays(t *testing.T) {
	t.Parallel()

	clientset := agentWithPod()

	err := k3dprovisioner.NewProvisioner(nil, "").RemoveAgentNodeForTest(
		t.Context(), clientset,
		func(context.Context, string) error { return errAgentRemoval },
		removedAgent, false,
	)
	require.ErrorIs(t, err, errAgentRemoval)

	node, err := clientset.CoreV1().Nodes().Get(t.Context(), removedAgent, metav1.GetOptions{})
	require.NoError(t, err)
	assert.False(t, node.Spec.Unschedulable)
}

// Once the container is gone, no later update finds the node. So the node must go even when the update
// is cancelled at that moment and the API server fails once.
func TestProvisioner_RemoveAgentNode_CancelledAfterContainer(t *testing.T) {
	t.Parallel()

	clientset := agentWithPod()
	tries := 0

	clientset.PrependReactor(
		"delete", "nodes",
		func(clienttesting.Action) (bool, runtime.Object, error) {
			tries++

			return tries == 1, nil, errAgentRemoval
		},
	)

	ctx, cancel := context.WithCancel(t.Context())
	err := k3dprovisioner.NewProvisioner(nil, "").RemoveAgentNodeForTest(
		ctx, clientset,
		func(context.Context, string) error {
			cancel()

			return nil
		},
		removedAgent, false,
	)
	require.NoError(t, err)
	assert.Equal(t, 2, tries)
	requireNoNode(t, clientset)
}
