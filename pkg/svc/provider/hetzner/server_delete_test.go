package hetzner_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/svc/provider/hetzner"
	"github.com/hetznercloud/hcloud-go/v2/hcloud"
	"github.com/stretchr/testify/require"
)

// TestDeleteServer_ReportsTheOutcomeOfTheDeletion proves that an accepted request is not yet a
// deleted server: the action Hetzner answers with decides.
func TestDeleteServer_ReportsTheOutcomeOfTheDeletion(t *testing.T) {
	t.Parallel()

	const accepted = `{"action":{"id":9,"command":"delete_server","status":"running","progress":0}}`

	testCases := map[string]struct {
		reply   string
		action  string
		wantErr error
	}{
		"deleted":                 {reply: accepted, action: `"status":"success"`},
		"answered without action": {reply: `{}`},
		"accepted and then failed": {
			reply:   accepted,
			action:  `"status":"error","error":{"code":"action_failed","message":"Action failed"}`,
			wantErr: hetzner.ErrHetznerActionFailed,
		},
	}

	for name, testCase := range testCases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			mux := http.NewServeMux()
			mux.HandleFunc("DELETE /servers/7", func(writer http.ResponseWriter, _ *http.Request) {
				writer.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(writer, testCase.reply)
			})
			mux.HandleFunc("GET /actions", func(writer http.ResponseWriter, _ *http.Request) {
				writer.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(writer,
					`{"actions":[{"id":9,"command":"delete_server",`+testCase.action+`}]}`)
			})

			srv := httptest.NewServer(mux)
			t.Cleanup(srv.Close)

			err := hetzner.NewProvider(newTestHcloudClient(t, srv.URL)).
				DeleteServer(t.Context(), &hcloud.Server{ID: 7, Name: "worker-1"})

			require.ErrorIs(t, err, testCase.wantErr)
		})
	}
}
