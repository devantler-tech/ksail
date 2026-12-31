package hetzner_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/devantler-tech/ksail/v7/pkg/svc/provider/hetzner"
	"github.com/hetznercloud/hcloud-go/v2/hcloud"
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

// handlerTransport answers requests in memory, so a test can run on synctest's clock.
type handlerTransport struct{ http.Handler }

func (h handlerTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	recorder := httptest.NewRecorder()
	h.ServeHTTP(recorder, request)

	return recorder.Result(), nil
}

// The extra wait after an interrupt is shared by all actions of one change, so that a change
// with many servers does not hold up the process for 30 seconds per server.
func TestInterruptedActionsShareOneExtraWait(t *testing.T) {
	t.Parallel()

	srv := newStatefulFirewallServer(t, 0, "running")

	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		actions := []setRulesTestAction{{ID: 77, Status: "running"}, {ID: 78, Status: "running"}}
		handler := http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			switch {
			case strings.HasSuffix(request.URL.Path, "/actions/set_rules"):
				cancel()
				writeJSONResponse(t, writer, map[string]any{"actions": actions})
			case strings.HasPrefix(request.URL.Path, "/actions"):
				id := request.URL.Query().Get("id")
				asked := slices.DeleteFunc(
					slices.Clone(actions),
					func(action setRulesTestAction) bool { return id != strconv.FormatInt(action.ID, 10) },
				)
				writeJSONResponse(t, writer, map[string]any{"actions": asked})
			default:
				srv.Config.Handler.ServeHTTP(writer, request)
			}
		})
		prov := hetzner.NewProvider(hcloud.NewClient(
			hcloud.WithToken("test-token"),
			hcloud.WithEndpoint("http://hetzner.test"),
			hcloud.WithHTTPClient(&http.Client{Transport: handlerTransport{handler}}),
		))

		start := time.Now()
		_, err := prov.GrantNestedAPIPort(ctx, "test-cluster", "nested-a", 30000)
		require.ErrorContains(t, err, "firewall lock retained")
		assert.InDelta(t, 30, time.Since(start).Seconds(), 5)
	})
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
	require.ErrorContains(t, err, `cluster "test-cluster"`)
	require.ErrorContains(t, err, "delete the lock in the Hetzner project and retry")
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
