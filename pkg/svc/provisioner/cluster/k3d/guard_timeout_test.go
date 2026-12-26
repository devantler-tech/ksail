package k3dprovisioner_test

import (
	"context"
	"testing"

	k3dprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/k3d"
	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admissionregistration/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

// TestApplyGuardPolicy_ReportsTimeout covers an API server that stops answering while an
// existing policy is updated: the caller must not take the old policy for the new one.
func TestApplyGuardPolicy_ReportsTimeout(t *testing.T) {
	t.Parallel()

	clientset := k8sfake.NewClientset(
		&admissionv1.ValidatingAdmissionPolicy{Name: "guard"},
	)
	clientset.PrependReactor("update", "validatingadmissionpolicies",
		func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, context.DeadlineExceeded
		})

	err := k3dprovisioner.ApplyPrivilegedPodGuardPolicyForTest(
		t.Context(), clientset, "guard", "nested",
	)
	require.ErrorIs(t, err, context.DeadlineExceeded)
}
