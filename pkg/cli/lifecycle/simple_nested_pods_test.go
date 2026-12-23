package lifecycle_test

import (
	"errors"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/cli/lifecycle"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

var errPodDeletionRefused = errors.New("pods is forbidden")

func ownedNamespace(name string) *corev1.Namespace {
	return &corev1.Namespace{
		Name: name,
		Labels: map[string]string{
			"ksail.io/managed-by": "ksail",
			"ksail.io/cluster":    "nested",
		},
	}
}

// The namespace goes first. While it terminates, no controller can replace a pod that stops.
func TestNestedCleanupStopsPodsOnceTheirNamespaceTerminates(t *testing.T) {
	t.Parallel()

	clientset := fake.NewClientset(ownedNamespace("k3k-nested"))

	require.NoError(t, lifecycle.DeleteNestedNamespacesForTest(t, clientset, "nested"))

	var deletions []string

	for _, action := range clientset.Actions() {
		switch deletion := action.(type) {
		case k8stesting.DeleteCollectionActionImpl:
			deletions = append(deletions, "pods in "+deletion.GetNamespace())

			require.NotNil(t, deletion.DeleteOptions.GracePeriodSeconds)
			// Zero would drop the pods from the API before the kubelet has stopped them.
			assert.Equal(t, int64(1), *deletion.DeleteOptions.GracePeriodSeconds)
		case k8stesting.DeleteActionImpl:
			deletions = append(deletions, "namespace "+deletion.GetName())
		}
	}

	assert.Equal(t, []string{"namespace k3k-nested", "pods in k3k-nested"}, deletions)
}

func TestNestedCleanupLeavesPodsInAnUnownedNamespace(t *testing.T) {
	t.Parallel()

	namespace := ownedNamespace("ksail-nested")
	namespace.Labels["ksail.io/managed-by"] = "someone-else"
	clientset := fake.NewClientset(namespace)

	require.NoError(t, lifecycle.DeleteNestedNamespacesForTest(t, clientset, "nested"))

	for _, action := range clientset.Actions() {
		assert.Equal(t, "get", action.GetVerb())
	}
}

// A namespace that is already gone may have a new owner, so its pods are left alone.
func TestNestedCleanupLeavesPodsWhenTheNamespaceIsAlreadyGone(t *testing.T) {
	t.Parallel()

	clientset := fake.NewClientset(ownedNamespace("ksail-nested"))
	clientset.PrependReactor("delete", "namespaces",
		func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewNotFound(corev1.Resource("namespaces"), "ksail-nested")
		})

	require.NoError(t, lifecycle.DeleteNestedNamespacesForTest(t, clientset, "nested"))

	for _, action := range clientset.Actions() {
		assert.NotEqual(t, "delete-collection", action.GetVerb())
	}
}

// Without the right to delete pods, the namespace still removes them after their own grace period.
func TestNestedCleanupSucceedsWithoutPodDeletionRights(t *testing.T) {
	t.Parallel()

	clientset := fake.NewClientset(ownedNamespace("vcluster-nested"))
	clientset.PrependReactor("delete-collection", "pods",
		func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, errPodDeletionRefused
		})

	require.NoError(t, lifecycle.DeleteNestedNamespacesForTest(t, clientset, "nested"))
}
