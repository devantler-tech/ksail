package kubeconform_test

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/devantler-tech/ksail/v7/pkg/client/kubeconform"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	invalidWidget = `{"required": ["spec"]}`
	refusedReason = "the server kept answering with HTTP 429 or 5xx"
)

// newSuppliedAndCatalog starts a supplied location that answers with the status, and a catalog.
// The client tries only once.
func newSuppliedAndCatalog(
	t *testing.T, status int,
) (*schemaCatalog, *kubeconform.Client, *kubeconform.ValidationOptions) {
	t.Helper()

	catalog, client := newSchemaCatalog(t)
	supplied, suppliedClient := newSchemaCatalog(t)
	supplied.answer(status, "")
	client.SetRetryConfig(1, time.Millisecond, time.Millisecond)

	opts := ignoreMissing(t.TempDir())
	opts.SchemaLocations = []string{
		suppliedClient.CatalogBaseURL() + "{{.ResourceKind}}.json",
	}

	return catalog, client, opts
}

func refusedStatuses() map[string]int {
	return map[string]int{
		"too many requests": http.StatusTooManyRequests,
		"server error":      http.StatusInternalServerError,
	}
}

func TestSchemaOfALaterLocationIsUsedWhenAnEarlierOneRefuses(t *testing.T) {
	t.Parallel()

	for name, status := range refusedStatuses() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			catalog, client, opts := newSuppliedAndCatalog(t, status)
			catalog.answer(http.StatusOK, `{"type": "object"}`)

			require.NoError(t, client.ValidateBytes(t.Context(), "a.yaml", []byte(widget), opts))
			requireRequests(t, catalog, 1, "catalog")

			// The saved schema is enough when every location refuses.
			catalog.answer(status, "")
			require.NoError(t, client.ValidateBytes(t.Context(), "a.yaml", []byte(widget), opts))
			requireRequests(t, catalog, 1, "catalog")
		})
	}
}

// The first location may have a schema, so nobody knows whether the resource is valid.
func TestRefusedSchemaThatNoOtherLocationHasFails(t *testing.T) {
	t.Parallel()

	for name, status := range refusedStatuses() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			_, client, opts := newSuppliedAndCatalog(t, status)

			err := client.ValidateBytes(t.Context(), "a.yaml", []byte(widget), opts)
			require.ErrorIs(t, err, kubeconform.ErrValidationFailed)
			require.ErrorContains(t, err, "Widget/demo: schema could not be downloaded")
			require.ErrorContains(t, err, refusedReason)
			require.Empty(t, missingRecords(t, opts.CacheDirectory))
		})
	}
}

func TestMissingSchemaInAnEarlierLocationIsNoRefusal(t *testing.T) {
	t.Parallel()

	catalog, client, opts := newSuppliedAndCatalog(t, http.StatusNotFound)
	require.NoError(t, client.ValidateBytes(t.Context(), "a.yaml", []byte(widget), opts))

	catalog.answer(http.StatusOK, invalidWidget)

	opts.CacheDirectory = t.TempDir()
	err := client.ValidateBytes(t.Context(), "a.yaml", []byte(widget), opts)
	require.ErrorContains(t, err, "missing property 'spec'")
	require.NotContains(t, err.Error(), "could not be downloaded")
}

// The catalog can be older than the supplied schema, so its verdict alone would mislead.
func TestRejectionByALaterLocationNamesTheRefusal(t *testing.T) {
	t.Parallel()

	catalog, client, opts := newSuppliedAndCatalog(t, http.StatusTooManyRequests)
	catalog.answer(http.StatusOK, invalidWidget)

	err := client.ValidateBytes(t.Context(), "a.yaml", []byte(widget), opts)
	require.ErrorContains(t, err, refusedReason)
	require.ErrorContains(t, err, "a later schema location rejects it")
	require.ErrorContains(t, err, "missing property 'spec'")
}

func TestOnlyModeAlsoUsesALaterLocation(t *testing.T) {
	t.Parallel()

	catalog, client, opts := newSuppliedAndCatalog(t, http.StatusTooManyRequests)
	catalog.answer(http.StatusOK, `{"type": "object"}`)

	opts.SchemaLocationsOnly = true
	opts.SchemaLocations = append(
		opts.SchemaLocations, client.CatalogBaseURL()+"{{.ResourceKind}}.json",
	)

	require.NoError(t, client.ValidateBytes(t.Context(), "a.yaml", []byte(widget), opts))
}

// Folders are validated at the same time, and most of them use the same types.
func TestParallelValidationsShareOneDownload(t *testing.T) {
	t.Parallel()

	const folders = 12

	var requests atomic.Int32

	server := httptest.NewServer(http.HandlerFunc(
		func(writer http.ResponseWriter, _ *http.Request) {
			requests.Add(1)
			time.Sleep(200 * time.Millisecond)

			_, _ = writer.Write([]byte(`{"type": "object"}`))
		},
	))
	t.Cleanup(server.Close)

	client := newFastRetryClient()
	client.SetCatalogBaseURL(server.URL + "/")

	directory := t.TempDir()

	var group sync.WaitGroup
	for range folders {
		group.Go(func() {
			assert.NoError(t, client.ValidateBytes(
				t.Context(), "a.yaml", []byte(widget), ignoreMissing(directory),
			))
		})
	}

	group.Wait()
	require.Equal(t, int32(1), requests.Load())
}

// A refresh promises the current schemas, so it must not settle for another location's.
func TestRefreshFailsWhenAnEarlierLocationRefuses(t *testing.T) {
	// The refresh clears records in the user's cache, so this test gets its own.
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", home)

	catalog, client, opts := newSuppliedAndCatalog(t, http.StatusTooManyRequests)
	catalog.answer(http.StatusOK, `{"type": "object"}`)

	refresh, err := kubeconform.NewSchemaRefresh()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, refresh.Close()) })

	err = client.PrecacheSchemas(t.Context(), []byte(widget), refresh.ValidationOptions(opts))
	require.ErrorContains(t, err, refusedReason)
	requireRequests(t, catalog, 0, "catalog")
}
