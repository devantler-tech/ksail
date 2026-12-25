package kubeconform_test

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/devantler-tech/ksail/v7/pkg/client/kubeconform"
	"github.com/stretchr/testify/require"
)

const widget = "apiVersion: example.com/v1\nkind: Widget\nmetadata: {name: demo}\n"

// schemaCatalog is a catalog whose answer can change between validations.
type schemaCatalog struct {
	requests atomic.Int32
	status   atomic.Int32
	body     atomic.Value
}

func (c *schemaCatalog) answer(status int, body string) {
	c.status.Store(int32(status)) //nolint:gosec // HTTP status codes fit in an int32.
	c.body.Store(body)
}

// newSchemaCatalog starts a catalog without schemas and a client that uses it.
func newSchemaCatalog(t *testing.T) (*schemaCatalog, *kubeconform.Client) {
	t.Helper()

	catalog := &schemaCatalog{}
	catalog.answer(http.StatusNotFound, "")

	server := httptest.NewServer(http.HandlerFunc(
		func(writer http.ResponseWriter, _ *http.Request) {
			catalog.requests.Add(1)
			writer.WriteHeader(int(catalog.status.Load()))

			body, _ := catalog.body.Load().(string)
			_, _ = writer.Write([]byte(body))
		},
	))
	t.Cleanup(server.Close)

	client := newFastRetryClient()
	client.SetCatalogBaseURL(server.URL + "/")

	return catalog, client
}

func ignoreMissing(directory string) *kubeconform.ValidationOptions {
	return &kubeconform.ValidationOptions{
		Strict:               true,
		IgnoreMissingSchemas: true,
		CacheDirectory:       directory,
	}
}

func missingRecords(t *testing.T, directory string) []string {
	t.Helper()

	records, err := filepath.Glob(filepath.Join(directory, "*.missing"))
	require.NoError(t, err)

	return records
}

func TestMissingSchemaIsNotRequestedAgain(t *testing.T) {
	t.Parallel()

	catalog, client := newSchemaCatalog(t)
	opts := ignoreMissing(t.TempDir())

	require.NoError(t, client.ValidateBytes(t.Context(), "a.yaml", []byte(widget), opts))
	require.Equal(t, int32(1), catalog.requests.Load())

	// The catalog now refuses every request, which must not matter for this type.
	catalog.answer(http.StatusTooManyRequests, "")

	require.NoError(t, client.ValidateBytes(t.Context(), "b.yaml", []byte(widget), opts))
	require.Equal(t, int32(1), catalog.requests.Load())

	// Another version of the type is another schema.
	other := []byte("apiVersion: example.com/v2\nkind: Widget\nmetadata: {name: demo}\n")
	require.Error(t, client.ValidateBytes(t.Context(), "c.yaml", other, opts))
}

func TestMissingSchemaIsRequestedAgainAfterADay(t *testing.T) {
	t.Parallel()

	for name, age := range map[string]time.Duration{
		"expired":         25 * time.Hour,
		"from the future": -time.Hour,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			catalog, client := newSchemaCatalog(t)
			directory := t.TempDir()
			opts := ignoreMissing(directory)

			require.NoError(t, client.ValidateBytes(t.Context(), "a.yaml", []byte(widget), opts))

			records := missingRecords(t, directory)
			require.Len(t, records, 1)

			changed := time.Now().Add(-age)
			require.NoError(t, os.Chtimes(records[0], changed, changed))
			catalog.answer(http.StatusOK, `{"required": ["spec"]}`)

			require.Error(t, client.ValidateBytes(t.Context(), "a.yaml", []byte(widget), opts))
			require.Equal(t, int32(2), catalog.requests.Load())
		})
	}
}

func TestOnlyAMissingSchemaIsRemembered(t *testing.T) {
	t.Parallel()

	for name, test := range map[string]struct {
		status int
		body   string
		fails  bool
	}{
		"refused":        {http.StatusTooManyRequests, "", true},
		"server error":   {http.StatusServiceUnavailable, "", true},
		"forbidden":      {http.StatusForbidden, "", true},
		"not a schema":   {http.StatusOK, "<html></html>", false},
		"found a schema": {http.StatusOK, `{"type": "object"}`, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			catalog, client := newSchemaCatalog(t)
			catalog.answer(test.status, test.body)

			directory := t.TempDir()

			err := client.ValidateBytes(
				t.Context(), "a.yaml", []byte(widget), ignoreMissing(directory),
			)
			require.Equal(t, test.fails, err != nil, "error: %v", err)
			require.Empty(t, missingRecords(t, directory))
		})
	}
}

// TestUnansweredRequestIsNotRememberedAsMissing covers a catalog that drops the
// connection or stops in the middle of its answer.
func TestUnansweredRequestIsNotRememberedAsMissing(t *testing.T) {
	t.Parallel()

	for name, answer := range map[string]http.HandlerFunc{
		"dropped": func(http.ResponseWriter, *http.Request) {
			panic(http.ErrAbortHandler)
		},
		"cut off": func(writer http.ResponseWriter, _ *http.Request) {
			writer.Header().Set("Content-Length", "100")
			_, _ = writer.Write([]byte("{"))
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			server := httptest.NewServer(answer)
			t.Cleanup(server.Close)

			client := newFastRetryClient()
			client.SetCatalogBaseURL(server.URL + "/")

			directory := t.TempDir()

			require.Error(t, client.ValidateBytes(
				t.Context(), "a.yaml", []byte(widget), ignoreMissing(directory),
			))
			require.Empty(t, missingRecords(t, directory))
		})
	}
}

func TestExcludedKindIsNotRememberedAsMissing(t *testing.T) {
	t.Parallel()

	for _, kind := range []string{"Widget", "example.com/v1/Widget"} {
		catalog, client := newSchemaCatalog(t)
		directory := t.TempDir()
		opts := ignoreMissing(directory)
		opts.SkipKinds = []string{kind}

		require.NoError(t, client.ValidateBytes(t.Context(), "a.yaml", []byte(widget), opts))
		require.Zero(t, catalog.requests.Load())
		require.Empty(t, missingRecords(t, directory))
	}
}

func TestRequiredSchemaStillFailsWhenRememberedAsMissing(t *testing.T) {
	t.Parallel()

	catalog, client := newSchemaCatalog(t)
	opts := ignoreMissing(t.TempDir())

	require.NoError(t, client.ValidateBytes(t.Context(), "a.yaml", []byte(widget), opts))

	opts.IgnoreMissingSchemas = false

	err := client.ValidateBytes(t.Context(), "a.yaml", []byte(widget), opts)
	require.ErrorContains(t, err, "could not find schema for Widget")
	require.Equal(t, int32(2), catalog.requests.Load())
}

func TestCachedSchemaIsUsedAlthoughTheTypeWasRememberedAsMissing(t *testing.T) {
	t.Parallel()

	catalog, client := newSchemaCatalog(t)
	opts := ignoreMissing(t.TempDir())
	require.NoError(t, client.ValidateBytes(t.Context(), "a.yaml", []byte(widget), opts))

	// A run that needs every schema downloads the one the catalog has since gained.
	catalog.answer(http.StatusOK, `{"required": ["spec"]}`)

	required := *opts
	required.IgnoreMissingSchemas = false
	require.Error(t, client.ValidateBytes(t.Context(), "a.yaml", []byte(widget), &required))

	require.Error(t, client.ValidateBytes(t.Context(), "a.yaml", []byte(widget), opts))
}

func TestSuppliedSchemaIsUsedWhenTheCatalogHasNone(t *testing.T) {
	t.Parallel()

	_, client := newSchemaCatalog(t)
	opts := ignoreMissing(t.TempDir())
	supplied := t.TempDir()
	opts.SchemaLocations = []string{filepath.Join(supplied, "{{.ResourceKind}}.json")}

	require.NoError(t, client.ValidateBytes(t.Context(), "a.yaml", []byte(widget), opts))

	schema := []byte(`{"required": ["spec"]}`)
	require.NoError(t, os.WriteFile(filepath.Join(supplied, "widget.json"), schema, 0o600))

	require.Error(t, client.ValidateBytes(t.Context(), "a.yaml", []byte(widget), opts))
}

func TestRememberedTypeStillGetsTheStrictChecks(t *testing.T) {
	t.Parallel()

	_, client := newSchemaCatalog(t)
	opts := ignoreMissing(t.TempDir())

	require.NoError(t, client.ValidateBytes(t.Context(), "a.yaml", []byte(widget), opts))

	duplicate := []byte(widget + "spec: {}\nspec: {}\n")
	require.Error(t, client.ValidateBytes(t.Context(), "a.yaml", duplicate, opts))
}

//nolint:paralleltest // The refresh target comes from environment variables.
func TestSchemaRefreshForgetsMissingSchemas(t *testing.T) {
	seedSchemaCache(t, nil)

	catalog, client := newSchemaCatalog(t)
	directory := kubeconform.DefaultSchemaCacheDir()
	opts := ignoreMissing("")

	require.NoError(t, client.ValidateBytes(t.Context(), "a.yaml", []byte(widget), opts))
	require.Len(t, missingRecords(t, directory), 1)

	// Starting is enough: the refresh fails for a type without a schema.
	refresh, err := kubeconform.NewSchemaRefresh()
	require.NoError(t, err)
	t.Cleanup(func() { _ = refresh.Close() })
	require.Empty(t, missingRecords(t, directory))

	refreshing := refresh.ValidationOptions(opts)
	require.Error(t, client.PrecacheSchemas(t.Context(), []byte(widget), refreshing))
	require.Equal(t, int32(2), catalog.requests.Load())

	// Resources found while validating are not fetched beforehand. For them the refresh
	// also asks the catalog itself, and leaves no record that would stop the commit.
	require.NoError(t, client.ValidateBytes(t.Context(), "a.yaml", []byte(widget), refreshing))
	require.Equal(t, int32(3), catalog.requests.Load())
	require.Empty(t, missingRecords(t, refreshing.CacheDirectory))
	require.NoError(t, refresh.Commit())
	require.Empty(t, missingRecords(t, directory))

	// The next ordinary run asks the catalog again.
	require.NoError(t, client.ValidateBytes(t.Context(), "a.yaml", []byte(widget), opts))
	require.Equal(t, int32(4), catalog.requests.Load())
}

// The engine reads a schema location as a URL and as a template. The cache folder's name
// must therefore never become part of one.
func TestCacheFolderNameMayHoldAnyCharacters(t *testing.T) {
	t.Parallel()

	for _, name := range []string{"100% done", "{{ draft"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			catalog, client := newSchemaCatalog(t)
			opts := ignoreMissing(filepath.Join(t.TempDir(), name))

			for range 2 {
				require.NoError(
					t,
					client.ValidateBytes(t.Context(), "a.yaml", []byte(widget), opts),
				)
			}

			require.Equal(t, int32(1), catalog.requests.Load())
		})
	}
}
