package lifecycle_test

import (
	"errors"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/cli/lifecycle"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admissionregistration/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

const (
	nestedGuardName = "ksail-k3k-nested-pod-security"
	otherGuardName  = "ksail-k3k-other-pod-security"
)

var (
	errGuardDeletionRefused     = errors.New("policies are forbidden")
	errNamespaceDeletionRefused = errors.New("namespaces are forbidden")
)

// podGuard is the policy and binding KSail puts on the host for one nested K3s cluster.
func podGuard(name string) []runtime.Object {
	return []runtime.Object{
		&admissionv1.ValidatingAdmissionPolicy{Name: name},
		&admissionv1.ValidatingAdmissionPolicyBinding{
			Name: name,
			Spec: admissionv1.ValidatingAdmissionPolicyBindingSpec{PolicyName: name},
		},
	}
}

// remainingGuards lists the guard policies and bindings left on the host.
func remainingGuards(t *testing.T, clientset *fake.Clientset) ([]string, []string) {
	t.Helper()

	admission := clientset.AdmissionregistrationV1()

	policies, err := admission.ValidatingAdmissionPolicies().
		List(t.Context(), metav1.ListOptions{})
	require.NoError(t, err)

	bindings, err := admission.ValidatingAdmissionPolicyBindings().
		List(t.Context(), metav1.ListOptions{})
	require.NoError(t, err)

	policyNames := make([]string, 0, len(policies.Items))
	for _, policy := range policies.Items {
		policyNames = append(policyNames, policy.Name)
	}

	bindingNames := make([]string, 0, len(bindings.Items))
	for _, binding := range bindings.Items {
		bindingNames = append(bindingNames, binding.Name)
	}

	return policyNames, bindingNames
}

// TestNestedCleanupRemovesTheClustersGuard reproduces #9022: the guard of a nested K3s cluster
// belongs to the whole host, so deleting the cluster's namespace left it behind.
func TestNestedCleanupRemovesTheClustersGuard(t *testing.T) {
	t.Parallel()

	objects := append(podGuard(nestedGuardName), podGuard(otherGuardName)...)
	clientset := fake.NewClientset(append(objects, ownedNamespace("k3k-nested"))...)

	require.NoError(t, lifecycle.DeleteNestedNamespacesForTest(t, clientset, "nested"))

	policies, bindings := remainingGuards(t, clientset)
	assert.Equal(t, []string{otherGuardName}, policies, "another cluster's policy must stay")
	assert.Equal(t, []string{otherGuardName}, bindings, "another cluster's binding must stay")
}

// The guard protects the namespace, so it stays whenever KSail does not delete that namespace.
func TestNestedCleanupKeepsTheGuardOfAnUnownedNamespace(t *testing.T) {
	t.Parallel()

	namespace := ownedNamespace("k3k-nested")
	namespace.Labels["ksail.io/managed-by"] = "someone-else"
	clientset := fake.NewClientset(append(podGuard(nestedGuardName), namespace)...)

	require.NoError(t, lifecycle.DeleteNestedNamespacesForTest(t, clientset, "nested"))

	policies, bindings := remainingGuards(t, clientset)
	assert.Equal(t, []string{nestedGuardName}, policies)
	assert.Equal(t, []string{nestedGuardName}, bindings)
}

func TestNestedCleanupReportsAGuardItCannotRemove(t *testing.T) {
	t.Parallel()

	clientset := fake.NewClientset(
		append(podGuard(nestedGuardName), ownedNamespace("k3k-nested"))...,
	)
	clientset.PrependReactor("delete", "validatingadmissionpolicies",
		func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, errGuardDeletionRefused
		})

	err := lifecycle.DeleteNestedNamespacesForTest(t, clientset, "nested")
	require.ErrorIs(t, err, errGuardDeletionRefused)
}

// A retry no longer finds the deleted namespace, so the guard error must not hide behind the other
// namespace's error.
func TestNestedCleanupReportsTheGuardNextToAnotherFailure(t *testing.T) {
	t.Parallel()

	clientset := fake.NewClientset(append(
		podGuard(nestedGuardName),
		ownedNamespace("k3k-nested"),
		ownedNamespace("vcluster-nested"),
	)...)
	clientset.PrependReactor("delete", "validatingadmissionpolicies",
		func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, errGuardDeletionRefused
		})
	clientset.PrependReactor("delete", "namespaces",
		func(action k8stesting.Action) (bool, runtime.Object, error) {
			deletion, ok := action.(k8stesting.DeleteAction)
			if ok && deletion.GetName() == "vcluster-nested" {
				return true, nil, errNamespaceDeletionRefused
			}

			return false, nil, nil
		})

	err := lifecycle.DeleteNestedNamespacesForTest(t, clientset, "nested")
	require.ErrorIs(t, err, errNamespaceDeletionRefused)
	require.ErrorIs(t, err, errGuardDeletionRefused)
}
