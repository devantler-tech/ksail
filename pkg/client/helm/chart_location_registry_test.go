package helm_test

import (
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/client/helm"
	"github.com/stretchr/testify/require"
)

// TestTemplateChartFollowsRepositoryIndexToRegistry covers HTTP repositories, such as
// Bitnami's, whose index points to an oci:// URL. The registry's certificate is not
// trusted, so the download fails; reaching the registry at all is what is tested.
func TestTemplateChartFollowsRepositoryIndexToRegistry(t *testing.T) {
	t.Parallel()

	for _, version := range []string{"", "1.0.0", "v1.0.0", "1.x", "^1.0.0"} {
		t.Run("version "+version, func(t *testing.T) {
			t.Parallel()
			requireRegistryContacted(t, version)
		})
	}
}

func requireRegistryContacted(t *testing.T, version string) {
	t.Helper()

	var connections atomic.Int32

	registry := httptest.NewUnstartedServer(http.NotFoundHandler())
	registry.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			connections.Add(1)
		}
	}
	registry.StartTLS()
	t.Cleanup(registry.Close)

	index := fmt.Sprintf(`apiVersion: v1
entries:
  demo:
    - apiVersion: v2
      name: demo
      version: 1.0.0
      urls:
        - oci://%s/charts/demo:1.0.0
`, strings.TrimPrefix(registry.URL, "https://"))

	repository := httptest.NewServer(
		http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
			_, _ = writer.Write([]byte(index))
		}),
	)
	t.Cleanup(repository.Close)

	client, err := helm.NewTemplateOnlyClient()
	require.NoError(t, err)

	_, err = client.TemplateChart(t.Context(), &helm.ChartSpec{
		ReleaseName: "demo",
		ChartName:   "demo",
		RepoURL:     repository.URL,
		Version:     version,
	})

	require.Error(t, err)
	require.NotContains(t, err.Error(), "missing registry client")
	require.Positive(t, connections.Load(), "the registry was never contacted: %v", err)
}
