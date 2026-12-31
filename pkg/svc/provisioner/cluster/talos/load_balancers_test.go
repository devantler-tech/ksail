package talosprovisioner_test

import (
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"
)

// balancedPoolServer is a pool server in a cluster with one service of the given type. It
// records when the server left the load balancers, and when Hetzner was asked to delete it.
type balancedPoolServer struct {
	*poolServerHarness

	left, gone time.Time
}

func newBalancedPoolServer(t *testing.T, service corev1.ServiceType) *balancedPoolServer {
	t.Helper()

	harness := &balancedPoolServer{poolServerHarness: newPoolServerHarness()}

	_, err := harness.clientset.CoreV1().Services("default").Create(t.Context(), &corev1.Service{
		Name: "web",
		Spec: corev1.ServiceSpec{Type: service},
	}, metav1.CreateOptions{})
	require.NoError(t, err)

	harness.clientset.PrependReactor("update", "nodes",
		func(action k8stesting.Action) (bool, runtime.Object, error) {
			update, ok := action.(k8stesting.UpdateAction)
			if !ok {
				return false, nil, nil
			}

			node, isNode := update.GetObject().(*corev1.Node)
			if isNode && node.Labels[corev1.LabelNodeExcludeBalancers] == "true" {
				assert.True(t, node.Spec.Unschedulable, "the server is drained first")

				harness.left = time.Now()
			}

			return false, nil, nil
		})
	harness.onDelete = func(string) {
		harness.mutex.Lock()
		defer harness.mutex.Unlock()

		harness.gone = time.Now()
	}

	return harness
}

func (h *balancedPoolServer) excludeLabel(t *testing.T) (string, bool) {
	t.Helper()

	node, err := h.clientset.CoreV1().Nodes().Get(t.Context(), poolServerOne, metav1.GetOptions{})
	require.NoError(t, err)

	value, present := node.Labels[corev1.LabelNodeExcludeBalancers]

	return value, present
}

func TestDrainedServerLeavesTheLoadBalancersBeforeItIsDeleted(t *testing.T) {
	t.Parallel()

	harness := newBalancedPoolServer(t, corev1.ServiceTypeLoadBalancer)

	require.NoError(t, harness.recycle(t, guardShortWait, poolServerOne))

	require.False(t, harness.left.IsZero(), "the server never left the load balancers")

	harness.mutex.Lock()
	defer harness.mutex.Unlock()

	assert.GreaterOrEqual(t, harness.gone.Sub(harness.left), guardShortWait)
}

func TestDrainedServerWithoutLoadBalancerIsDeletedAtOnce(t *testing.T) {
	t.Parallel()

	harness := newBalancedPoolServer(t, corev1.ServiceTypeClusterIP)

	require.NoError(t, harness.recycle(t, guardShortWait, poolServerOne))

	assert.True(t, harness.left.IsZero())
	assert.Equal(t, []string{poolServerOne}, harness.deletedServers())
}

func TestServerThatStaysServesTheLoadBalancersAgain(t *testing.T) {
	t.Parallel()

	harness := newBalancedPoolServer(t, corev1.ServiceTypeLoadBalancer)
	harness.refuseDelete = true

	require.Error(t, harness.recycle(t, guardShortWait, poolServerOne))

	require.False(t, harness.left.IsZero(), "the server never left the load balancers")

	_, present := harness.excludeLabel(t)
	assert.False(t, present)
	harness.requireLeftRunning(t, poolServerOne)
}

func TestServerThatStaysKeepsTheLabelOfSomeoneElse(t *testing.T) {
	t.Parallel()

	harness := newBalancedPoolServer(t, corev1.ServiceTypeLoadBalancer)
	harness.refuseDelete = true

	node, err := harness.clientset.CoreV1().Nodes().
		Get(t.Context(), poolServerOne, metav1.GetOptions{})
	require.NoError(t, err)

	node.Labels = map[string]string{corev1.LabelNodeExcludeBalancers: ""}
	_, err = harness.clientset.CoreV1().Nodes().Update(t.Context(), node, metav1.UpdateOptions{})
	require.NoError(t, err)

	require.Error(t, harness.recycle(t, guardShortWait, poolServerOne))

	value, present := harness.excludeLabel(t)
	assert.True(t, present)
	assert.Empty(t, value)
}

func TestServerThatStaysKeepsALabelThatSomeoneElseSetFirst(t *testing.T) {
	t.Parallel()

	harness := newBalancedPoolServer(t, corev1.ServiceTypeLoadBalancer)
	harness.refuseDelete = true

	nodes := corev1.SchemeGroupVersion.WithResource("nodes")

	var once sync.Once

	harness.clientset.PrependReactor("update", "nodes",
		func(action k8stesting.Action) (bool, runtime.Object, error) {
			update, ok := action.(k8stesting.UpdateAction)
			if !ok {
				return false, nil, nil
			}

			node, isNode := update.GetObject().(*corev1.Node)
			if !isNode || node.Labels[corev1.LabelNodeExcludeBalancers] != "true" {
				return false, nil, nil
			}

			var conflict error

			once.Do(func() {
				other := node.DeepCopy()
				other.Labels[corev1.LabelNodeExcludeBalancers] = ""
				require.NoError(t, harness.clientset.Tracker().Update(nodes, other, ""))

				conflict = apierrors.NewConflict(nodes.GroupResource(), node.Name, nil)
			})

			//nolint:wrapcheck // a conflict is recognised by its exact error
			return conflict != nil, nil, conflict
		})

	require.Error(t, harness.recycle(t, guardShortWait, poolServerOne))

	value, present := harness.excludeLabel(t)
	assert.True(t, present, "KSail removed a label that it had not set")
	assert.Empty(t, value)
}
