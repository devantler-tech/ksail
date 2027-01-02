package talosprovisioner_test

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	talosprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/talos"
	"github.com/hetznercloud/hcloud-go/v2/hcloud"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRemoveHetznerNodes_CleanupFailurePreservesServer(t *testing.T) {
	t.Parallel()

	for _, testCase := range []struct {
		name         string
		address      string
		leaveFailure bool
	}{
		{name: "missing target address"},
		{name: "connection failure", address: "192.0.2.1"},
		{name: "leave failure", address: "192.0.2.1", leaveFailure: true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			transport := &membershipCloudTransport{address: testCase.address}

			provisioner := talosprovisioner.NewProvisioner(
				nil, hetznerScaleDownOptions(t, http.StatusNotFound),
			).WithInfraProvider(newMembershipCloud(transport)).
				WithLogWriter(io.Discard).
				WithTalosAPIRetryConfig(testRetryMaxAttempts, testRetryBaseWait, testRetryMaxWait)
			if testCase.leaveFailure {
				provisioner.WithEtcdClientFactoryForTest(
					func(context.Context, string) (talosprovisioner.EtcdMembershipClientForTest, error) {
						return &membershipClient{leaveErr: errMembershipUnavailable}, nil
					},
				)
			}

			result := clusterupdate.NewEmptyUpdateResult()

			err := provisioner.RemoveHetznerNodesForTest(
				t.Context(),
				"scale-cluster",
				talosprovisioner.RoleControlPlane,
				1,
				result,
			)

			require.Error(t, err)
			assert.Empty(
				t,
				transport.writes,
				"membership failure must precede every infrastructure mutation",
			)
			assert.Empty(t, result.AppliedChanges)
			assert.Len(t, result.FailedChanges, 1)

			if testCase.leaveFailure {
				assert.ErrorIs(t, err, errMembershipUnavailable)
			}
		})
	}
}

func TestRemoveHetznerControlPlaneRejectsUnreadableLonghorn(t *testing.T) {
	t.Parallel()

	transport := &membershipCloudTransport{address: "192.0.2.1"}
	membership := &membershipClient{}
	provisioner := talosprovisioner.NewProvisioner(
		nil, hetznerScaleDownOptions(t, http.StatusForbidden),
	).WithInfraProvider(newMembershipCloud(transport)).
		WithLogWriter(io.Discard).
		WithEtcdClientFactoryForTest(
			func(context.Context, string) (talosprovisioner.EtcdMembershipClientForTest, error) {
				return membership, nil
			},
		)

	result := clusterupdate.NewEmptyUpdateResult()
	err := provisioner.RemoveHetznerNodesForTest(
		t.Context(), "scale-cluster", talosprovisioner.RoleControlPlane, 1, result,
	)

	require.ErrorIs(t, err, talosprovisioner.ErrPoolServerStorageUnconfirmed)
	assert.Empty(t, membership.calls, "storage must be checked before etcd membership changes")
	assert.Empty(t, transport.writes, "unreadable Longhorn must prevent server deletion")
	assert.Empty(t, result.AppliedChanges)
	assert.Len(t, result.FailedChanges, 1)
}

func hetznerScaleDownOptions(t *testing.T, volumesStatus int) *talosprovisioner.Options {
	t.Helper()

	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/nodes", func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(writer, `{"apiVersion":"v1","kind":"NodeList","items":[]}`)
	})
	mux.HandleFunc(
		"GET /apis/longhorn.io/v1beta2/volumes",
		func(writer http.ResponseWriter, _ *http.Request) {
			http.Error(writer, http.StatusText(volumesStatus), volumesStatus)
		},
	)

	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)

	return talosprovisioner.NewOptions().
		WithTalosconfigPath(filepath.Join(t.TempDir(), "missing-talosconfig")).
		WithKubeconfigPath(autoscalerBaselineKubeconfig(t, server.URL)).
		WithKubeconfigContext("test").
		WithDrainTimeout(guardShortWait)
}

// TestWaitForNewHetznerNodesReachable_NoServersIsNoOp verifies the post-config
// reachability wait is a no-op (no dialing, no error) when there are no new nodes.
func TestWaitForNewHetznerNodesReachable_NoServersIsNoOp(t *testing.T) {
	t.Parallel()

	provisioner := talosprovisioner.NewProvisioner(nil, nil).WithLogWriter(io.Discard)

	err := provisioner.WaitForNewHetznerNodesReachableForTest(
		context.Background(), nil, talosprovisioner.RoleWorker,
	)
	require.NoError(t, err)
}

// TestWaitForNewHetznerNodesReachable_WaitsAndSurfacesFailure verifies that
// scale-up's post-config wait actually polls the new node for reachability and
// surfaces a failure (with the role in the error) rather than returning success
// without waiting. This is the guard that stops the in-place config reconciliation
// from racing a just-created node's install+reboot — the cause of the reported
// "connection refused" failure when scaling Hetzner workers.
func TestWaitForNewHetznerNodesReachable_WaitsAndSurfacesFailure(t *testing.T) {
	t.Parallel()

	provisioner := talosprovisioner.NewProvisioner(nil, nil).WithLogWriter(io.Discard)

	// RFC 5737 TEST-NET-1 address: guaranteed unroutable, so the node is never
	// reachable. The cancelled context aborts the wait promptly without a real dial.
	server := &hcloud.Server{Name: "prod-worker-4"}
	server.PublicNet.IPv4.IP = net.ParseIP("192.0.2.1")

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := provisioner.WaitForNewHetznerNodesReachableForTest(
		ctx, []*hcloud.Server{server}, talosprovisioner.RoleWorker,
	)

	require.Error(t, err)
	assert.Contains(t, err.Error(), talosprovisioner.RoleWorker,
		"error should name the role of the nodes that never became reachable")
}

func TestRemoveHetznerWorkersPreservesServerWithoutKubernetesAccess(t *testing.T) {
	t.Parallel()

	transport := &membershipCloudTransport{worker: true, address: "192.0.2.1"}
	kubeconfig := filepath.Join(t.TempDir(), "missing-kubeconfig")
	provisioner := talosprovisioner.NewProvisioner(
		nil, talosprovisioner.NewOptions().WithKubeconfigPath(kubeconfig),
	).WithInfraProvider(newMembershipCloud(transport)).WithLogWriter(io.Discard)

	result := clusterupdate.NewEmptyUpdateResult()
	err := provisioner.RemoveHetznerNodesForTest(
		t.Context(), "scale-cluster", talosprovisioner.RoleWorker, 1, result,
	)

	require.ErrorContains(t, err, "kubeconfig")
	assert.Empty(t, transport.writes, "worker removal must check storage before a cloud write")
	assert.Empty(t, result.AppliedChanges)
}
