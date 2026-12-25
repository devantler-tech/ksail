package talosprovisioner_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/client/docker"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	talosprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/talos"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/network"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// nodeAPI is a Kubernetes API with one node, or none if nodeAddress is empty. It records requests
// and answers a deletion with status.
func nodeAPI(requests *[]string, nodeAddress string, status int) http.HandlerFunc {
	return func(writer http.ResponseWriter, request *http.Request) {
		body, _ := io.ReadAll(request.Body)
		*requests = append(*requests, request.Method+" "+request.URL.Path+" "+string(body))

		writer.Header().Set("Content-Type", "application/json")

		if request.Method == http.MethodGet {
			if nodeAddress == "" {
				writer.WriteHeader(http.StatusNotFound)
				_, _ = writer.Write(
					[]byte(`{"kind":"Status","apiVersion":"v1","reason":"NotFound","code":404}`),
				)

				return
			}

			_, _ = fmt.Fprintf(
				writer,
				`{"kind":"Node","apiVersion":"v1","metadata":{"uid":"node-uid"},
"status":{"addresses":[{"type":"InternalIP","address":%q}]}}`,
				nodeAddress,
			)

			return
		}

		writer.WriteHeader(status)
		_, _ = writer.Write([]byte(`{"kind":"Status","apiVersion":"v1"}`))
	}
}

// removeNode removes the last node of a role from a cluster whose Kubernetes API answers with
// status and says the node has nodeAddress. It returns the requests it received,
// the output and the update result.
func removeNode(
	t *testing.T,
	role, containerAddress, nodeAddress string,
	status int,
) ([]string, string, *clusterupdate.UpdateResult) {
	t.Helper()

	var requests []string

	server := httptest.NewServer(nodeAPI(&requests, nodeAddress, status))
	t.Cleanup(server.Close)

	kubeconfig := filepath.Join(t.TempDir(), "kubeconfig")
	require.NoError(t, os.WriteFile(kubeconfig, fmt.Appendf(nil, `apiVersion: v1
kind: Config
current-context: admin@scale-cluster
clusters: [{name: scale-cluster, cluster: {server: %q}}]
contexts: [{name: admin@scale-cluster, context: {cluster: scale-cluster, user: admin}}]
users: [{name: admin, user: {}}]
`, server.URL), 0o600))

	client := docker.NewMockAPIClient(t)
	client.EXPECT().ContainerList(mock.Anything, mock.Anything).Return(
		[]container.Summary{
			nodeContainer(
				"node-1",
				role,
				"192.0.2.1",
			),
			nodeContainer("node-2", role, containerAddress),
		}, nil,
	)
	client.EXPECT().ContainerStop(mock.Anything, "node-2", mock.Anything).Return(nil)
	client.EXPECT().ContainerRemove(mock.Anything, "node-2", mock.Anything).Return(nil)

	var output bytes.Buffer

	result := clusterupdate.NewEmptyUpdateResult()
	provisioner := talosprovisioner.NewProvisioner(
		nil, talosprovisioner.NewOptions().WithKubeconfigPath(kubeconfig),
	).WithDockerClient(client).WithLogWriter(&output).WithEtcdClientFactoryForTest(
		func(context.Context, string) (talosprovisioner.EtcdMembershipClientForTest, error) {
			return &membershipClient{}, nil
		},
	)

	require.NoError(t, provisioner.RemoveDockerNodesForTest(
		t.Context(), "scale-cluster", role, 1, result,
	))

	return requests, output.String(), result
}

func nodeContainer(containerID, role, address string) container.Summary {
	index := strings.TrimPrefix(containerID, "node-")

	return container.Summary{
		ID: containerID, Names: []string{"/scale-cluster-" + role + "-" + index},
		NetworkSettings: &container.NetworkSettingsSummary{
			Networks: map[string]*network.EndpointSettings{"scale-cluster": {IPAddress: address}},
		},
	}
}

func TestRemovedDockerNodeIsDeletedFromKubernetes(t *testing.T) {
	t.Parallel()

	for _, role := range []string{talosprovisioner.RoleWorker, talosprovisioner.RoleControlPlane} {
		t.Run(role, func(t *testing.T) {
			t.Parallel()

			requests, _, result := removeNode(t, role, "192.0.2.2", "192.0.2.2", http.StatusOK)

			require.Len(t, requests, 2)
			assert.Contains(t, requests[1], "DELETE /api/v1/nodes/scale-cluster-"+role+"-2 ")
			assert.Contains(t, requests[1], "node-uid")
			assert.Len(t, result.AppliedChanges, 1)
		})
	}
}

func TestRemovedDockerNodeThatStaysListedIsOnlyReported(t *testing.T) {
	t.Parallel()

	_, output, result := removeNode(
		t, talosprovisioner.RoleWorker, "192.0.2.2", "192.0.2.2", http.StatusForbidden,
	)

	assert.Contains(t, output, "Failed to remove stale node object scale-cluster-worker-2")
	assert.Len(t, result.AppliedChanges, 1)
	assert.Empty(t, result.FailedChanges)
}

// The context can point to another cluster that has a node with the same name.
func TestNodeOfAnotherClusterIsNotDeleted(t *testing.T) {
	t.Parallel()

	requests, output, result := removeNode(
		t, talosprovisioner.RoleWorker, "192.0.2.2", "192.0.2.99", http.StatusOK,
	)

	assert.Equal(t, []string{"GET /api/v1/nodes/scale-cluster-worker-2 "}, requests)
	assert.Contains(t, output, "may still be listed in Kubernetes")
	assert.Len(t, result.AppliedChanges, 1)
}

func TestRemovedDockerNodeThatNeverJoinedGivesNoWarning(t *testing.T) {
	t.Parallel()

	_, output, result := removeNode(
		t, talosprovisioner.RoleWorker, "192.0.2.2", "", http.StatusOK)

	assert.NotContains(t, output, "may still be listed")
	assert.Len(t, result.AppliedChanges, 1)
}

// Docker reports no address for a stopped container.
func TestRemovedDockerNodeThatWasStoppedSaysWhyItStaysListed(t *testing.T) {
	t.Parallel()

	requests, output, result := removeNode(
		t, talosprovisioner.RoleWorker, "", "192.0.2.2", http.StatusOK,
	)

	assert.Empty(t, requests)
	assert.Contains(t, output, "its container is stopped")
	assert.Len(t, result.AppliedChanges, 1)
}
