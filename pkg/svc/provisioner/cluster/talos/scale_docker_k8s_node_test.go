package talosprovisioner_test

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/client/docker"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	talosprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/talos"
	"github.com/docker/docker/api/types/container"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// removeWorker removes the only worker of a cluster whose Kubernetes API answers with
// status, and returns the requests it received, the output and the update result.
func removeWorker(t *testing.T, status int) ([]string, string, *clusterupdate.UpdateResult) {
	t.Helper()

	var requests []string

	server := httptest.NewServer(http.HandlerFunc(
		func(writer http.ResponseWriter, request *http.Request) {
			requests = append(requests, request.Method+" "+request.URL.Path)

			writer.Header().Set("Content-Type", "application/json")
			writer.WriteHeader(status)
			_, _ = writer.Write([]byte(`{"kind":"Status","apiVersion":"v1"}`))
		},
	))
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
		[]container.Summary{{ID: "w-1", Names: []string{"/scale-cluster-worker-1"}}}, nil,
	)
	client.EXPECT().ContainerStop(mock.Anything, "w-1", mock.Anything).Return(nil)
	client.EXPECT().ContainerRemove(mock.Anything, "w-1", mock.Anything).Return(nil)

	var output bytes.Buffer

	result := clusterupdate.NewEmptyUpdateResult()
	provisioner := talosprovisioner.NewProvisioner(
		nil, talosprovisioner.NewOptions().WithKubeconfigPath(kubeconfig),
	).WithDockerClient(client).WithLogWriter(&output)

	require.NoError(t, provisioner.RemoveDockerNodesForTest(
		t.Context(), "scale-cluster", talosprovisioner.RoleWorker, 1, result,
	))

	return requests, output.String(), result
}

func TestRemovedDockerNodeIsDeletedFromKubernetes(t *testing.T) {
	t.Parallel()

	requests, _, result := removeWorker(t, http.StatusOK)

	assert.Equal(t, []string{"DELETE /api/v1/nodes/scale-cluster-worker-1"}, requests)
	assert.Len(t, result.AppliedChanges, 1)
}

func TestRemovedDockerNodeThatStaysListedIsOnlyReported(t *testing.T) {
	t.Parallel()

	_, output, result := removeWorker(t, http.StatusForbidden)

	assert.Contains(t, output, "Failed to remove stale node object scale-cluster-worker-1")
	assert.Len(t, result.AppliedChanges, 1)
	assert.Empty(t, result.FailedChanges)
}
