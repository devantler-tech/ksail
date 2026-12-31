package talosprovisioner_test

import (
	"context"
	"fmt"
	"testing"

	talosprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/talos"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

type clusterWrite struct {
	name, resource string
	stored         runtime.Object
	write          func(ctx context.Context, clientset *fake.Clientset) error
}

// TestClusterWritesReportTimeout covers an API server that stops answering during a read or a
// write. The caller must get the error: without it, it goes on as if the object was written.
func TestClusterWritesReportTimeout(t *testing.T) {
	t.Parallel()

	pendingImage := autoscalerSecretFor(t, "new-image", nil)
	pendingImage.Annotations = map[string]string{
		"ksail.io/autoscaler-image-rollout-pending": "new-image",
	}

	for _, testCase := range []clusterWrite{
		{
			name: "finished image rollout", resource: "secrets", stored: pendingImage,
			write: func(ctx context.Context, clientset *fake.Clientset) error {
				return talosprovisioner.AcknowledgeAutoscalerImageForTest(
					ctx, clientset, "new-image", pendingImage,
				)
			},
		},
		{
			name: "hcloud Secret", resource: "secrets",
			stored: &corev1.Secret{Name: "hcloud", Namespace: "kube-system"},
			write: func(ctx context.Context, clientset *fake.Clientset) error {
				return talosprovisioner.UpdateHcloudSecretForTest(
					ctx, clientset, map[string][]byte{"network": []byte("new-network")},
				)
			},
		},
		{
			name: "node", resource: "nodes", stored: &corev1.Node{Name: "worker-1"},
			write: func(ctx context.Context, clientset *fake.Clientset) error {
				return talosprovisioner.UpdateLatestNodeForTest(
					ctx, clientset, "worker-1", func(node *corev1.Node) bool {
						node.Spec.Unschedulable = true

						return true
					},
				)
			},
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			testCase.requireTimeoutReported(t)
		})
	}
}

func (w clusterWrite) requireTimeoutReported(t *testing.T) {
	t.Helper()

	// Without a fault the same call writes, so the cases below fail for the timeout only.
	clientset := fake.NewClientset(w.stored.DeepCopyObject())
	require.NoError(t, w.write(t.Context(), clientset))

	actions := clientset.Actions()
	require.Equal(t, "update", actions[len(actions)-1].GetVerb())

	for _, verb := range []string{"get", "update"} {
		clientset := fake.NewClientset(w.stored.DeepCopyObject())
		clientset.PrependReactor(verb, w.resource,
			func(k8stesting.Action) (bool, runtime.Object, error) {
				return true, nil, context.DeadlineExceeded
			})

		require.ErrorIs(t, w.write(t.Context(), clientset), context.DeadlineExceeded, verb)
	}
}

// TestImageUpgradeReleasesACordonThatLandedWithoutAnAnswer covers an update that reaches the API
// server while its answer gets lost, for example on Ctrl-C. The upgrade stops before the node
// changes, so the node must take new Pods again.
func TestImageUpgradeReleasesACordonThatLandedWithoutAnAnswer(t *testing.T) {
	t.Parallel()

	clientset := fake.NewClientset(&corev1.Node{Name: "worker-1"})
	cordoned := false

	clientset.PrependReactor("update", "nodes",
		func(action k8stesting.Action) (bool, runtime.Object, error) {
			update, isUpdate := action.(k8stesting.UpdateAction)
			if cordoned || !isUpdate {
				return false, nil, nil
			}

			cordoned = true

			err := clientset.Tracker().Update(
				corev1.SchemeGroupVersion.WithResource("nodes"), update.GetObject(), "",
			)
			if err != nil {
				return true, nil, fmt.Errorf("store the cordon: %w", err)
			}

			return true, nil, context.Canceled
		})

	err := talosprovisioner.NewProvisioner(nil, nil).
		MarkImageUpgradeCordonForTest(t.Context(), clientset, "worker-1")
	require.ErrorIs(t, err, context.Canceled)
	require.True(t, cordoned)

	node, err := clientset.CoreV1().Nodes().Get(t.Context(), "worker-1", metav1.GetOptions{})
	require.NoError(t, err)
	require.False(t, node.Spec.Unschedulable)
	require.Empty(t, node.Annotations)
}
