package hetzner_test

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/devantler-tech/ksail/v7/pkg/svc/provider/hetzner"
	"github.com/hetznercloud/hcloud-go/v2/hcloud"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// listAttempts is the first server listing plus its bounded retries.
const listAttempts = 1 + hetzner.DefaultTransientRetryCount

type listRetryCase struct {
	name         string
	status       int
	code         string
	failures     int
	wantRequests int
	wantError    bool
}

func listRetryCases() []listRetryCase {
	return []listRetryCase{
		{"UnavailableOnce", http.StatusServiceUnavailable, "unavailable", 1, 2, false},
		{"UnauthorizedOnce", http.StatusUnauthorized, "unauthorized", 1, 2, false},
		{
			"UnauthorizedThroughout",
			http.StatusUnauthorized, "unauthorized", listAttempts, listAttempts, true,
		},
		{"ForbiddenIsFinal", http.StatusForbidden, "forbidden", 1, 1, true},
	}
}

// client answers the first requests with the case's error and then an empty
// server list, counting every request the provider sends.
func (testCase listRetryCase) client(requests *int) *hcloud.Client {
	transport := statusWaitTransport(func(request *http.Request) (*http.Response, error) {
		*requests++

		status, body := http.StatusOK, `{"servers":[]}`
		if *requests <= testCase.failures {
			status = testCase.status
			body = `{"error":{"code":"` + testCase.code + `","message":"test fault"}}`
		}

		return &http.Response{
			StatusCode: status,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    request,
		}, nil
	})

	return hcloud.NewClient(
		hcloud.WithToken("test-token"),
		hcloud.WithHTTPClient(&http.Client{Transport: transport}),
	)
}

// A brief Hetzner fault while listing servers must not fail a cluster update.
// The fake clock runs the real backoff without waiting for it.
func TestListNodes_RetriesBriefFaults(t *testing.T) {
	t.Parallel()

	for _, testCase := range listRetryCases() {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				var requests int

				prov := hetzner.NewProvider(testCase.client(&requests))
				started := time.Now()

				_, err := prov.ListNodes(t.Context(), "test-cluster")

				assert.Equal(t, testCase.wantRequests, requests)
				assert.LessOrEqual(t, time.Since(started), 30*time.Second)

				if testCase.wantError {
					require.True(t, hcloud.IsError(err, hcloud.ErrorCode(testCase.code)))
					require.ErrorContains(t, err, "failed to list servers")

					return
				}

				require.NoError(t, err)
			})
		})
	}
}
