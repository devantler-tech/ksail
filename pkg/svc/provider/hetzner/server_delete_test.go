package hetzner_test

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/svc/provider/hetzner"
	"github.com/hetznercloud/hcloud-go/v2/hcloud"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// deleteServer deletes a server whose deletion runs on the first poll and has the given
// status afterwards. It returns how often the action was polled.
func deleteServer(t *testing.T, status string) (int32, error) {
	t.Helper()

	var polls atomic.Int32

	reply := func(writer http.ResponseWriter, body string) {
		writer.Header().Set("Content-Type", "application/json")
		_, _ = writer.Write([]byte(body))
	}
	mux := http.NewServeMux()
	mux.HandleFunc("DELETE /servers/7", func(writer http.ResponseWriter, _ *http.Request) {
		reply(writer, `{"action":{"id":9,"command":"delete_server","status":"running"}}`)
	})
	mux.HandleFunc("GET /actions", func(writer http.ResponseWriter, _ *http.Request) {
		now := status
		if polls.Add(1) == 1 {
			now = "running"
		}

		reply(writer, `{"actions":[{"id":9,"command":"delete_server","status":"`+now+
			`","error":{"code":"action_failed","message":"still there"}}]}`)
	})

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	err := hetzner.NewProvider(newTestHcloudClient(t, srv.URL)).DeleteServer(
		t.Context(), &hcloud.Server{ID: 7, Name: "worker-1"},
	)

	return polls.Load(), err
}

func TestDeleteServer_WaitsUntilTheServerIsGone(t *testing.T) {
	t.Parallel()

	polls, err := deleteServer(t, "success")

	require.NoError(t, err)
	assert.GreaterOrEqual(t, polls, int32(2), "the deletion was still running")
}

func TestDeleteServer_ReportsADeletionThatFailed(t *testing.T) {
	t.Parallel()

	_, err := deleteServer(t, "error")

	require.ErrorIs(t, err, hetzner.ErrHetznerActionFailed)
}

func TestDeleteServer_AcceptsAnAnswerWithoutAnAction(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		_, _ = writer.Write([]byte(`{}`))
	}))
	t.Cleanup(srv.Close)

	err := hetzner.NewProvider(newTestHcloudClient(t, srv.URL)).DeleteServer(
		t.Context(), &hcloud.Server{ID: 7, Name: "worker-1"},
	)

	require.NoError(t, err)
}
