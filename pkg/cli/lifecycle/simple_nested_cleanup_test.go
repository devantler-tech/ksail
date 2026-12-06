package lifecycle_test

import (
	"path/filepath"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/cli/lifecycle"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

func TestKubernetesCleanupTargetsOwnedNamespaceBeforeRecoveringOrphans(t *testing.T) {
	t.Setenv(v1alpha1.DefaultHetznerTokenEnvVar, "")

	owned := &corev1.Namespace{}
	owned.Name = "vcluster-demo"
	owned.Labels = map[string]string{
		"ksail.io/managed-by": "ksail",
		"ksail.io/cluster":    "demo",
	}

	unowned := &corev1.Namespace{}
	unowned.Name = "k3k-demo"
	client := fake.NewSimpleClientset(owned, unowned)
	provisioner := lifecycle.NewKubernetesCleanupProvisionerForTest(
		client, "demo", filepath.Join(t.TempDir(), "kubeconfig"),
	)

	require.NoError(t, provisioner.Delete(t.Context(), "demo"))

	var (
		namespaces   int
		grantTargets []string
	)

	for _, action := range client.Actions() {
		if action.Matches("delete", "namespaces") {
			namespaces++

			deleteAction, ok := action.(k8stesting.DeleteAction)
			require.True(t, ok)
			assert.Equal(t, "vcluster-demo", deleteAction.GetName())
		}

		if action.Matches("get", "services") {
			grantTargets = append(grantTargets, action.GetNamespace())
		}
	}

	assert.Equal(t, 1, namespaces)
	assert.Equal(
		t,
		[]string{"vcluster-demo"},
		grantTargets,
		"only the owned namespace needs a grant check",
	)
}

func TestKubernetesCleanupKeepsLifecycleGuardForOrphanRecovery(t *testing.T) {
	t.Setenv(v1alpha1.DefaultHetznerTokenEnvVar, "")

	node := &corev1.Node{Spec: corev1.NodeSpec{ProviderID: "hcloud://42"}}
	node.Name = "fixture-node"

	lease := &coordinationv1.Lease{}
	lease.Name = "ksail-nested-api.ksail-demo"
	lease.Namespace = metav1.NamespaceSystem

	client := fake.NewSimpleClientset(node, lease)
	provisioner := lifecycle.NewKubernetesCleanupProvisionerForTest(
		client, "demo", filepath.Join(t.TempDir(), "kubeconfig"),
	)

	err := provisioner.Delete(t.Context(), "demo")
	require.Error(t, err)
	assert.True(t, apierrors.IsAlreadyExists(err))
}
