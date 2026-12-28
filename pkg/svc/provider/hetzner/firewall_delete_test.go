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

// firewallDeleteClient serves one owned firewall and refuses to delete it with
// the given error until releasedAfter has passed.
func firewallDeleteClient(
	status int,
	code string,
	releasedAfter time.Duration,
	deletes *int,
) *hcloud.Client {
	started := time.Now()

	transport := statusWaitTransport(func(request *http.Request) (*http.Response, error) {
		reply, body := http.StatusOK, `{"firewalls":[{"id":11,"name":"test-cluster-firewall",`+
			`"rules":[],"applied_to":[],"labels":`+ownedLabels+`}]}`

		if request.Method == http.MethodDelete {
			*deletes++

			reply, body = http.StatusNoContent, ""
			if time.Since(started) < releasedAfter {
				reply = status
				body = `{"error":{"code":"` + code + `","message":"test fault"}}`
			}
		}

		return &http.Response{
			StatusCode: reply,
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

// Hetzner can report a firewall in use for minutes after its servers are deleted.
// The fake clock runs the real wait without waiting for it.
func TestDeleteFirewall_WaitsUntilHetznerReleasesIt(t *testing.T) {
	t.Parallel()

	const never = 24 * time.Hour

	for _, testCase := range []struct {
		name          string
		status        int
		code          hcloud.ErrorCode
		releasedAfter time.Duration
		wantError     bool
		wantAtMost    time.Duration
	}{
		{
			"released after three minutes",
			http.StatusUnprocessableEntity, hcloud.ErrorCodeResourceInUse,
			3 * time.Minute, false, 4 * time.Minute,
		},
		{
			"never released",
			http.StatusUnprocessableEntity, hcloud.ErrorCodeResourceInUse,
			never, true, hetzner.DefaultFirewallReleaseTimeout + time.Minute,
		},
		{
			"refused for another reason",
			http.StatusForbidden, hcloud.ErrorCodeForbidden,
			never, true, time.Minute,
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				var deletes int

				started := time.Now()
				prov := hetzner.NewProvider(firewallDeleteClient(
					testCase.status, string(testCase.code), testCase.releasedAfter, &deletes,
				))

				err := prov.DeleteFirewallForTest(t.Context(), ownershipCluster)

				assert.LessOrEqual(t, time.Since(started), testCase.wantAtMost)
				assert.Greater(t, deletes, 1)

				if testCase.wantError {
					require.True(t, hcloud.IsError(err, testCase.code), "got %v", err)

					return
				}

				require.NoError(t, err)
			})
		})
	}
}
