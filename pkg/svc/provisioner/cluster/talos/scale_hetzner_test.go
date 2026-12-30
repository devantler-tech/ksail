package talosprovisioner_test

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	talosprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/talos"
	"github.com/hetznercloud/hcloud-go/v2/hcloud"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
)

const (
	hetznerScaleTestCluster    = "scale-cluster"
	scaleLonghornVolumesPath   = "/apis/longhorn.io/v1beta2/volumes"
	scaleLonghornNodesPath     = "/apis/longhorn.io/v1beta2/nodes"
	scaleLonghornNamespacePath = "/api/v1/namespaces/longhorn-system"
	scaleLonghornVolumeList    = `{"apiVersion":"longhorn.io/v1beta2","kind":"VolumeList","items":[]}`
	scaleKubeNotFound          = `{"apiVersion":"v1","kind":"Status","status":"Failure","reason":"NotFound","code":404}`
	scaleKubeForbidden         = `{"apiVersion":"v1","kind":"Status","status":"Failure","reason":"Forbidden","code":403}`
)

func TestHetznerScaleNodeIndicesReservesLonghornWorkerNames(t *testing.T) {
	t.Parallel()

	provisioner := newHetznerScaleTestProvisioner(t, map[string]scaleKubeResponse{
		scaleLonghornVolumesPath: {http.StatusOK, scaleLonghornVolumeList},
		scaleLonghornNodesPath: {
			http.StatusOK,
			`{"apiVersion":"longhorn.io/v1beta2","kind":"NodeList","items":[
			{"metadata":{"name":"scale-cluster-worker-2","namespace":"longhorn-system"}},
			{"metadata":{"name":"scale-cluster-worker-3","namespace":"longhorn-system"}},
			{"metadata":{"name":"scale-cluster-worker-5","namespace":"longhorn-system"}},
			{"metadata":{"name":"other-cluster-worker-4","namespace":"longhorn-system"}}
		]}`,
		},
	})
	existing := []*hcloud.Server{
		{Name: "scale-cluster-worker-1"},
		{Name: "scale-cluster-worker-3"},
	}

	indices, err := provisioner.HetznerScaleNodeIndicesForTest(
		t.Context(), existing, hetznerScaleTestCluster, talosprovisioner.RoleWorker, 2,
	)
	require.NoError(t, err)
	assert.Equal(t, []int{4, 6}, indices)
}

func TestHetznerScaleNodeIndicesReclaimsWorkerNamesWithoutLonghorn(t *testing.T) {
	t.Parallel()

	provisioner := newHetznerScaleTestProvisioner(t, map[string]scaleKubeResponse{
		scaleLonghornVolumesPath:   {http.StatusNotFound, scaleKubeNotFound},
		scaleLonghornNamespacePath: {http.StatusNotFound, scaleKubeNotFound},
	})
	existing := []*hcloud.Server{
		{Name: "scale-cluster-worker-1"},
		{Name: "scale-cluster-worker-3"},
	}

	indices, err := provisioner.HetznerScaleNodeIndicesForTest(
		t.Context(), existing, hetznerScaleTestCluster, talosprovisioner.RoleWorker, 2,
	)
	require.NoError(t, err)
	assert.Equal(t, []int{2, 4}, indices)
}

func TestHetznerScaleNodeIndicesControlPlaneNeedsNoKubeconfig(t *testing.T) {
	t.Parallel()

	provisioner := talosprovisioner.NewProvisioner(nil, talosprovisioner.NewOptions().
		WithKubeconfigPath(filepath.Join(t.TempDir(), "missing-kubeconfig"))).
		WithLogWriter(io.Discard)
	existing := []*hcloud.Server{
		{Name: "scale-cluster-control-plane-1"},
		{Name: "scale-cluster-control-plane-3"},
	}

	indices, err := provisioner.HetznerScaleNodeIndicesForTest(
		t.Context(), existing, hetznerScaleTestCluster, talosprovisioner.RoleControlPlane, 2,
	)
	require.NoError(t, err)
	assert.Equal(t, []int{2, 4}, indices)
}

func TestAddHetznerNodesLonghornLookupFailurePreventsCloudWrites(t *testing.T) {
	t.Parallel()

	transport := &membershipCloudTransport{worker: true, address: "192.0.2.1"}
	provisioner := newHetznerScaleTestProvisioner(t, map[string]scaleKubeResponse{
		scaleLonghornVolumesPath: {http.StatusOK, scaleLonghornVolumeList},
		scaleLonghornNodesPath:   {http.StatusForbidden, scaleKubeForbidden},
	}).WithInfraProvider(newMembershipCloud(transport)).
		WithHetznerOptions(v1alpha1.OptionsHetzner{NetworkCIDR: "10.0.0.0/16"})

	result := clusterupdate.NewEmptyUpdateResult()
	err := provisioner.AddHetznerNodesForTest(
		t.Context(), hetznerScaleTestCluster, talosprovisioner.RoleWorker, 1, result,
	)
	assert.Empty(t, transport.writes, "Longhorn lookup must succeed before any Hetzner write")
	assert.Empty(t, result.AppliedChanges)
	require.Error(t, err)
	assert.True(t, apierrors.IsForbidden(err), "expected Kubernetes to refuse the lookup: %v", err)
}

type scaleKubeResponse struct {
	status int
	body   string
}

func newHetznerScaleTestProvisioner(
	t *testing.T, responses map[string]scaleKubeResponse,
) *talosprovisioner.Provisioner {
	t.Helper()

	server := httptest.NewServer(
		http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			response, exists := responses[request.URL.Path]
			if request.Method != http.MethodGet || !exists {
				t.Errorf("unexpected Kubernetes request: %s %s", request.Method, request.URL.Path)
				writer.WriteHeader(http.StatusBadRequest)

				return
			}

			writer.Header().Set("Content-Type", "application/json")
			writer.WriteHeader(response.status)
			_, _ = io.WriteString(writer, response.body)
		}),
	)
	t.Cleanup(server.Close)

	kubeContext := "admin@" + hetznerScaleTestCluster
	kubeconfig := writeKubeconfigSelecting(
		t,
		kubeContext,
		map[string]string{kubeContext: server.URL},
	)

	return talosprovisioner.NewProvisioner(nil, talosprovisioner.NewOptions().
		WithKubeconfigPath(kubeconfig)).WithLogWriter(io.Discard)
}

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

			provisioner := newClientErrProvisioner(
				t,
			).WithInfraProvider(newMembershipCloud(transport))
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
