//go:build !windows

package kubernetes_test

import (
	"context"
	"os"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	coordinationv1 "k8s.io/api/coordination/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// The Lease has no expiry, so an interrupted process must release it before it stops.
//
//nolint:paralleltest // The signal reaches every operation of this process that holds a Lease.
func TestNestedAPILifecycleReleasesLeaseWhenInterrupted(t *testing.T) {
	cloud := newAPIGrantCloud(t)
	provider, client := newAPIGrantProviderWithClient(t, cloud, ownedNode)

	err := provider.WithNestedAPILifecycle(
		t.Context(), "ksail-demo", func(ctx context.Context) error {
			require.NoError(t, syscall.Kill(os.Getpid(), syscall.SIGTERM))

			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(10 * time.Second):
				return errGatewayUnavailable
			}
		},
	)
	require.ErrorIs(t, err, context.Canceled)

	leases, err := client.CoordinationV1().Leases(metav1.NamespaceSystem).
		List(t.Context(), metav1.ListOptions{})
	require.NoError(t, err)
	assert.Empty(t, leases.Items)
}

// An operation can finish although an interrupt arrived. The caller must still learn about it,
// so that a recreate does not go on from delete to create.
//
//nolint:paralleltest // The signal reaches every operation of this process that holds a Lease.
func TestNestedAPILifecycleReportsInterruptAfterFinishedOperation(t *testing.T) {
	cloud := newAPIGrantCloud(t)
	provider := newAPIGrantProvider(t, cloud, ownedNode)

	err := provider.WithNestedAPILifecycle(
		t.Context(), "ksail-demo", func(ctx context.Context) error {
			require.NoError(t, syscall.Kill(os.Getpid(), syscall.SIGTERM))
			<-ctx.Done()

			return nil
		},
	)
	require.ErrorContains(t, err, "interrupted")
}

func TestBusyLifecycleNamesItsLease(t *testing.T) {
	t.Parallel()

	cloud := newAPIGrantCloud(t)
	provider, client := newAPIGrantProviderWithClient(t, cloud, ownedNode)

	lease := &coordinationv1.Lease{}
	lease.Name = "ksail-nested-api.ksail-demo"
	lease.CreationTimestamp = metav1.NewTime(time.Now().Add(-3 * time.Hour))

	_, err := client.CoordinationV1().Leases(metav1.NamespaceSystem).
		Create(t.Context(), lease, metav1.CreateOptions{})
	require.NoError(t, err)

	err = provider.RevokeNestedAPIGrant(t.Context(), "ksail-demo")
	require.ErrorContains(t, err, "kube-system/ksail-nested-api.ksail-demo")
	require.ErrorContains(t, err, "3h")
}
