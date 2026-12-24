package lifecycle_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/cli/lifecycle"
	"github.com/devantler-tech/ksail/v7/pkg/k8s"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Deleting a nested cluster must look at the host cluster the documented variables choose, also
// without a ksail.yaml (#9017).
func TestKubernetesClusterIsManagedHonoursHostVariables(t *testing.T) {
	var currentCalls, chosenCalls atomic.Int32

	notFound := func(calls *atomic.Int32) *httptest.Server {
		server := httptest.NewServer(http.HandlerFunc(
			func(writer http.ResponseWriter, _ *http.Request) {
				calls.Add(1)
				writer.Header().Set("Content-Type", "application/json")
				writer.WriteHeader(http.StatusNotFound)
				_, _ = fmt.Fprint(
					writer,
					`{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"NotFound","code":404}`,
				)
			}))
		t.Cleanup(server.Close)

		return server
	}
	current, chosen := notFound(&currentCalls), notFound(&chosenCalls)

	path := filepath.Join(t.TempDir(), "config")
	require.NoError(t, os.WriteFile(path, fmt.Appendf(nil, `apiVersion: v1
kind: Config
clusters:
- {name: current, cluster: {server: %q}}
- {name: chosen, cluster: {server: %q}}
contexts:
- {name: current, context: {cluster: current, user: test}}
- {name: chosen, context: {cluster: chosen, user: test}}
users:
- {name: test, user: {}}
current-context: current
`, current.URL, chosen.URL), 0o600))
	t.Setenv(k8s.HostKubeconfigEnvVar, path)
	t.Setenv(k8s.HostContextEnvVar, "chosen")

	managed, err := lifecycle.KubernetesClusterIsManaged(
		t.Context(), "demo", v1alpha1.OptionsKubernetes{},
	)
	require.NoError(t, err)
	assert.False(t, managed)
	assert.Positive(t, chosenCalls.Load())
	assert.Zero(t, currentCalls.Load())
}
