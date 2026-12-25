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

	for requested, expected := range map[string]string{
		"": "2.0.0", "1.0.0": "1.0.0", "v1.0.0": "1.0.0", "1.x": "1.2.0", "~1.0.0": "1.0.0",
	} {
		t.Run("version "+requested, func(t *testing.T) {
			t.Parallel()
			requireChartRequested(t, requested, expected)
		})
	}
}

func requireChartRequested(t *testing.T, requested, expected string) {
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

	host := strings.TrimPrefix(registry.URL, "https://")

	var index strings.Builder

	index.WriteString("apiVersion: v1\nentries:\n  demo:\n")

	for _, version := range []string{"2.0.0", "1.2.0", "1.0.0"} {
		fmt.Fprintf(&index, `    - apiVersion: v2
      name: demo
      version: %[1]s
      urls:
        - oci://%[2]s/charts/demo:%[1]s
`, version, host)
	}

	repository := httptest.NewServer(
		http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
			_, _ = writer.Write([]byte(index.String()))
		}),
	)
	t.Cleanup(repository.Close)

	client, err := helm.NewTemplateOnlyClient()
	require.NoError(t, err)

	_, err = client.TemplateChart(t.Context(), &helm.ChartSpec{
		ReleaseName: "demo",
		ChartName:   "demo",
		RepoURL:     repository.URL,
		Version:     requested,
	})

	require.Error(t, err)
	require.NotContains(t, err.Error(), "missing registry client")
	require.Positive(t, connections.Load(), "the registry was never contacted: %v", err)
	require.Contains(t, err.Error(), "/manifests/"+expected)
}
