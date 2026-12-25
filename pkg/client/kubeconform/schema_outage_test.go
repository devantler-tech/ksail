package kubeconform_test

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/client/kubeconform"
	"github.com/stretchr/testify/require"
)

// downloadsPerAttempt is how often kubeconform's own HTTP client requests a
// schema (one request and two retries) before it gives up.
const downloadsPerAttempt = 3

// TestValidateRetriesAfterSchemaServerOutage covers a schema server that stays
// unavailable for longer than kubeconform's own retries. The error it then
// returns names no HTTP status, so it must be recognised as temporary by itself.
func TestValidateRetriesAfterSchemaServerOutage(t *testing.T) {
	t.Parallel()

	for _, status := range []int{http.StatusTooManyRequests, http.StatusServiceUnavailable} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			t.Parallel()

			var requests atomic.Int32

			server := httptest.NewServer(http.HandlerFunc(
				func(writer http.ResponseWriter, _ *http.Request) {
					if requests.Add(1) <= downloadsPerAttempt {
						writer.WriteHeader(status)

						return
					}

					_, _ = writer.Write([]byte(`{"type":"object"}`))
				},
			))
			t.Cleanup(server.Close)

			err := newFastRetryClient().ValidateBytes(
				t.Context(),
				"config-map.yaml",
				[]byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: example\n"),
				&kubeconform.ValidationOptions{
					SchemaLocations:     []string{server.URL + "/{{.ResourceKind}}.json"},
					SchemaLocationsOnly: true,
					CacheDirectory:      t.TempDir(),
				},
			)
			require.NoError(t, err)
			require.Equal(t, int32(downloadsPerAttempt+1), requests.Load())
		})
	}
}
