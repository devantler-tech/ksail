package kubeconform_test

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/devantler-tech/ksail/v7/pkg/client/kubeconform"
	"github.com/stretchr/testify/require"
)

const (
	gadget        = "apiVersion: example.com/v1\nkind: Gadget\nmetadata: {name: demo}\n"
	objectSchema  = `{"type": "object"}`
	downloadLimit = 2 * time.Second
)

// newStuckServer starts a server that sends the first part and then never finishes its answer.
func newStuckServer(t *testing.T, firstPart string) (string, *atomic.Int32) {
	t.Helper()

	requests, done := &atomic.Int32{}, make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(
		func(writer http.ResponseWriter, request *http.Request) {
			requests.Add(1)

			if firstPart != "" {
				_, _ = writer.Write([]byte(firstPart))
				_ = http.NewResponseController(writer).Flush()
			}

			select {
			case <-request.Context().Done():
			case <-done:
			}
		},
	))
	t.Cleanup(server.Close)
	t.Cleanup(func() { close(done) })

	return server.URL + "/{{.ResourceKind}}.json", requests
}

func saveSchema(t *testing.T, directory, address, schema string) {
	t.Helper()

	name := sha256.Sum256([]byte(address))
	require.NoError(t, os.WriteFile(
		filepath.Join(directory, hex.EncodeToString(name[:])), []byte(schema), 0o600,
	))
}

func TestSchemaDownloadThatNeverEnds(t *testing.T) {
	t.Parallel()

	for name, firstPart := range map[string]string{"no answer": "", "half an answer": `{"type":`} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			catalog, client := newSchemaCatalog(t)
			catalog.answer(http.StatusOK, objectSchema)
			client.SetSchemaDownloadLimit(downloadLimit)

			stuck, requests := newStuckServer(t, firstPart)
			opts := ignoreMissing(t.TempDir())
			opts.SchemaLocations = []string{stuck}

			require.NoError(t, client.ValidateBytes(t.Context(), "a.yaml", []byte(widget), opts))
			requireRequests(t, catalog, 1, "the next location is asked")

			// Other types and files do not wait for the same server again.
			require.NoError(t, client.ValidateBytes(t.Context(), "b.yaml", []byte(gadget), opts))
			requireRequests(t, catalog, 2, "the next location is asked")
			require.Equal(t, int32(1), requests.Load())
		})
	}
}

func TestDefaultSchemaTimeoutFallsBackOnTheSameHost(t *testing.T) {
	t.Parallel()

	var registryRequests, catalogRequests atomic.Int32

	mux := http.NewServeMux()
	mux.HandleFunc("/registry/", func(_ http.ResponseWriter, request *http.Request) {
		registryRequests.Add(1)
		<-request.Context().Done()
	})
	mux.HandleFunc("/catalog/", func(writer http.ResponseWriter, _ *http.Request) {
		catalogRequests.Add(1)

		_, _ = writer.Write([]byte(objectSchema))
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)

	client := newFastRetryClient()
	client.SetSchemaDownloadLimit(downloadLimit)
	client.SetRegistryBaseURL(server.URL + "/registry/")
	client.SetCatalogBaseURL(server.URL + "/catalog/")

	opts := &kubeconform.ValidationOptions{CacheDirectory: t.TempDir()}

	manifest := []byte("apiVersion: v1\nkind: ConfigMap\nmetadata: {name: demo}\n")
	err := client.ValidateBytes(t.Context(), "a.yaml", manifest, opts)
	require.Equal(t, int32(1), registryRequests.Load())
	require.Equal(t, int32(1), catalogRequests.Load(), "fallback schema lookup: %v", err)
	require.NoError(t, err)

	// Another type can use the catalog without waiting for the registry again.
	require.NoError(t, client.ValidateBytes(t.Context(), "b.yaml", []byte(networkPolicy), opts))
	require.Equal(t, int32(1), registryRequests.Load())
	require.Equal(t, int32(2), catalogRequests.Load())
}

func TestSchemaDownloadThatNeverEndsWithoutAnotherLocation(t *testing.T) {
	t.Parallel()

	stuck, requests := newStuckServer(t, "")
	client := newFastRetryClient()
	client.SetSchemaDownloadLimit(downloadLimit)

	opts := &kubeconform.ValidationOptions{
		SchemaLocations: []string{stuck}, SchemaLocationsOnly: true, CacheDirectory: t.TempDir(),
	}
	address := strings.Replace(stuck, "{{.ResourceKind}}", "widget", 1)

	err := client.ValidateBytes(t.Context(), "a.yaml", []byte(widget+"---\n"+gadget), opts)
	require.ErrorIs(t, err, kubeconform.ErrValidationFailed)
	require.ErrorContains(t, err, address+": the server did not deliver it in time (limit: 2s)")
	require.ErrorContains(t, err, "Gadget/demo")
	require.ErrorContains(t, err, "does not ask it again in this run")
	require.Equal(t, int32(1), requests.Load())

	// A saved schema needs no server.
	saveSchema(t, opts.CacheDirectory, address, objectSchema)
	require.NoError(t, client.ValidateBytes(t.Context(), "a.yaml", []byte(widget), opts))
}

func TestSchemaDownloadRetryAfterBeyondLimit(t *testing.T) {
	t.Parallel()

	for _, status := range []int{http.StatusTooManyRequests, http.StatusServiceUnavailable} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			t.Parallel()

			var primaryRequests atomic.Int32

			mux := http.NewServeMux()
			mux.HandleFunc(
				"/primary/widget.json",
				func(writer http.ResponseWriter, _ *http.Request) {
					primaryRequests.Add(1)
					writer.Header().Set("Retry-After", "3600")
					writer.WriteHeader(status)
				},
			)
			mux.HandleFunc(
				"/alternate/widget.json",
				func(writer http.ResponseWriter, _ *http.Request) {
					_, _ = writer.Write([]byte(objectSchema))
				},
			)
			server := httptest.NewServer(mux)
			t.Cleanup(server.Close)

			client := newFastRetryClient()
			client.SetSchemaDownloadLimit(downloadLimit)

			opts := &kubeconform.ValidationOptions{
				SchemaLocations:     []string{server.URL + "/primary/{{.ResourceKind}}.json"},
				SchemaLocationsOnly: true,
				CacheDirectory:      t.TempDir(),
			}
			err := client.ValidateBytes(t.Context(), "a.yaml", []byte(widget), opts)
			require.Equal(t, int32(1), primaryRequests.Load())

			opts.SchemaLocations = append(
				opts.SchemaLocations,
				server.URL+"/alternate/{{.ResourceKind}}.json",
			)
			fallbackErr := client.ValidateBytes(t.Context(), "a.yaml", []byte(widget), opts)

			require.ErrorIs(t, err, kubeconform.ErrValidationFailed)
			require.ErrorContains(t, err, "HTTP status "+strconv.Itoa(status))
			require.NotContains(t, err.Error(), "the server did not deliver it in time")
			require.NoError(t, fallbackErr)
		})
	}
}

func TestSchemaDownloadRetryAfterWithinLimit(t *testing.T) {
	t.Parallel()

	var requests atomic.Int32

	server := httptest.NewServer(
		http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
			if requests.Add(1) == 1 {
				writer.Header().Set("Retry-After", "0")
				writer.WriteHeader(http.StatusTooManyRequests)

				return
			}

			_, _ = writer.Write([]byte(objectSchema))
		}),
	)
	t.Cleanup(server.Close)

	client := newFastRetryClient()
	client.SetRetryConfig(1, time.Millisecond, time.Millisecond)
	client.SetSchemaDownloadLimit(downloadLimit)

	opts := &kubeconform.ValidationOptions{
		SchemaLocations:     []string{server.URL + "/{{.ResourceKind}}.json"},
		SchemaLocationsOnly: true,
		CacheDirectory:      t.TempDir(),
	}

	require.NoError(t, client.ValidateBytes(t.Context(), "a.yaml", []byte(widget), opts))
	require.Equal(t, int32(2), requests.Load())
}

// The engine reads saved schemas by address, so KSail must save them under the same address.
func TestDefaultLocationHasTheAddressOfTheEngine(t *testing.T) {
	t.Parallel()

	client := newFastRetryClient()
	client.SetSchemaDownloadLimit(time.Nanosecond)

	opts := &kubeconform.ValidationOptions{
		SchemaLocations: []string{"default"}, SchemaLocationsOnly: true, Strict: true,
		CacheDirectory: t.TempDir(),
	}
	saveSchema(t, opts.CacheDirectory, "https://raw.githubusercontent.com/yannh/"+
		"kubernetes-json-schema/master/master-standalone-strict/configmap-v1.json", objectSchema)

	manifest := []byte("apiVersion: v1\nkind: ConfigMap\nmetadata: {name: demo}\n")
	require.NoError(t, client.ValidateBytes(t.Context(), "a.yaml", manifest, opts))
}

func TestClientsOfOneRefreshWaitForAServerOnlyOnce(t *testing.T) {
	t.Parallel()

	refresh, err := kubeconform.NewSchemaRefresh()
	require.NoError(t, err)
	t.Cleanup(func() { _ = refresh.Close() })

	stuck, requests := newStuckServer(t, "")
	opts := refresh.ValidationOptions(&kubeconform.ValidationOptions{
		SchemaLocations: []string{stuck}, SchemaLocationsOnly: true,
	})

	for _, manifest := range []string{widget, gadget} {
		client := newFastRetryClient()
		client.SetSchemaDownloadLimit(downloadLimit)
		require.Error(t, client.PrecacheSchemas(t.Context(), []byte(manifest), opts))
	}

	require.Equal(t, int32(1), requests.Load())
}
