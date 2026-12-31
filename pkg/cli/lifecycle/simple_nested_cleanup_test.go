package lifecycle_test

import (
	"errors"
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
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

var errFixtureAccessDenied = errors.New("fixture access denied")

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

	var acquired []string

	for _, action := range client.Actions() {
		if action.Matches("create", "leases") {
			createAction, ok := action.(k8stesting.CreateAction)
			require.True(t, ok)

			lease, ok := createAction.GetObject().(*coordinationv1.Lease)
			require.True(t, ok)

			acquired = append(acquired, lease.Name)
		}
	}

	assert.Contains(t, acquired, "ksail-nested-api.k3k-demo")
	assert.Contains(t, acquired, "ksail-nested-api.vcluster-demo")
}

func TestKubernetesCleanupKeepsVerifiedTargetWhenAnotherNamespaceIsForbidden(t *testing.T) {
	t.Setenv(v1alpha1.DefaultHetznerTokenEnvVar, "")

	owned := &corev1.Namespace{}
	owned.Name = "ksail-demo"
	owned.UID = "owned-id"
	owned.Labels = map[string]string{"ksail.io/managed-by": "ksail", "ksail.io/cluster": "demo"}

	client := fake.NewSimpleClientset(owned)
	client.PrependReactor(
		"get",
		"namespaces",
		func(action k8stesting.Action) (bool, runtime.Object, error) {
			get, ok := action.(k8stesting.GetAction)
			if !ok || get.GetName() != "k3k-demo" {
				return false, nil, nil
			}

			err := apierrors.NewForbidden(
				corev1.Resource("namespaces"),
				"k3k-demo",
				errFixtureAccessDenied,
			)

			return true, nil, err
		},
	)
	provisioner := lifecycle.NewKubernetesCleanupProvisionerForTest(
		client, "demo", filepath.Join(t.TempDir(), "kubeconfig"),
	)

	require.NoError(t, provisioner.Delete(t.Context(), "demo"))
	_, err := client.CoreV1().Namespaces().Get(t.Context(), "ksail-demo", metav1.GetOptions{})
	require.True(t, apierrors.IsNotFound(err))
}
