package hetzner_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/devantler-tech/ksail/v7/pkg/svc/provider/hetzner"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An interrupted wait does not mean that the rule change failed. KSail asks once more, so the
// interrupted create can take its own rule back.
func TestGrantNestedAPIPortFinishesInterruptedActionWait(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	srv := newStatefulFirewallServer(t, 0, "running")
	handler := srv.Config.Handler

	var asked atomic.Int32

	server := httptest.NewServer(
		http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			if !strings.HasPrefix(request.URL.Path, "/actions") {
				handler.ServeHTTP(writer, request)

				return
			}

			status := "success"

			if asked.Add(1) == 1 {
				status = "running"

				cancel()
			}

			action := setRulesTestAction{ID: 77, Status: status, Progress: 100}
			writeJSONResponse(t, writer, map[string]any{
				"action": action, "actions": []setRulesTestAction{action},
			})
		}),
	)
	t.Cleanup(server.Close)

	prov := hetzner.NewProvider(newTestHcloudClient(t, server.URL))

	created, err := prov.GrantNestedAPIPort(ctx, "test-cluster", "nested-a", 30000)
	require.NoError(t, err)
	require.True(t, created)
	require.ErrorIs(t, ctx.Err(), context.Canceled)
	assert.Zero(t, srv.locks.Active(), "a finished change releases its reservation")

	srv.mu.Lock()
	srv.actionStatus = "success"
	srv.mu.Unlock()

	require.NoError(t, prov.RevokeNestedAPIPort(t.Context(), "test-cluster", "nested-a"))
	assert.NotContains(t, srv.grantedNestedClusters(), nestedGrantPrefix+"nested-a")
}

func TestRetainedFirewallLockIsNamedAndDeletedWithItsCluster(t *testing.T) {
	t.Parallel()

	// The provider never confirms the change, so the lock stays behind.
	srv := newStatefulFirewallServer(t, 0, "running")
	handler := srv.Config.Handler
	server := httptest.NewServer(
		http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			if request.Method == http.MethodDelete && request.URL.Path == "/firewalls/9" {
				writer.WriteHeader(http.StatusNoContent)

				return
			}

			handler.ServeHTTP(writer, request)
		}),
	)
	t.Cleanup(server.Close)

	prov := hetzner.NewProvider(newTestHcloudClient(t, server.URL))
	_, err := prov.GrantNestedAPIPort(t.Context(), "test-cluster", "nested-a", 30000)
	require.Error(t, err)
	require.Equal(t, 1, srv.locks.Active())

	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()

	err = prov.SyncFirewallRules(ctx, "test-cluster", nil)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.ErrorContains(t, err, `cluster "test-cluster"`)
	require.ErrorContains(t, err, "ID 1000000")

	require.NoError(t, prov.DeleteFirewallAndLockForTest(t.Context(), "another-cluster"))
	assert.Equal(t, 1, srv.locks.Active(), "another cluster's lock stays")

	require.NoError(t, prov.DeleteFirewallAndLockForTest(t.Context(), "test-cluster"))
	assert.Zero(t, srv.locks.Active())
}
