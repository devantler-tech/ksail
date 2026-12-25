package nested_test

import (
	"context"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/internal/nested"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

// TestUpsertSecret_ReportsTimeout covers an API server that stops answering while an existing
// Secret is updated: the caller must not take the old Secret for the new one.
func TestUpsertSecret_ReportsTimeout(t *testing.T) {
	t.Parallel()

	secret := &corev1.Secret{Name: "kubeconfig", Namespace: "nested"}

	for _, verb := range []string{"get", "update"} {
		t.Run(verb, func(t *testing.T) {
			t.Parallel()

			clientset := k8sfake.NewClientset(secret.DeepCopy())
			clientset.PrependReactor(verb, "secrets",
				func(k8stesting.Action) (bool, runtime.Object, error) {
					return true, nil, context.DeadlineExceeded
				})

			err := nested.UpsertSecret(t.Context(), clientset, secret.DeepCopy())
			require.ErrorIs(t, err, context.DeadlineExceeded)
		})
	}
}
