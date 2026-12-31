package kubeconform_test

import (
	"context"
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
			require.ErrorContains(t, err, "Widget/demo: schema could not be loaded")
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
	require.NotContains(t, err.Error(), "could not be loaded")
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
	t.Setenv("LOCALAPPDATA", home)

	catalog, client, opts := newSuppliedAndCatalog(t, http.StatusTooManyRequests)
	catalog.answer(http.StatusOK, `{"type": "object"}`)

	refresh, err := kubeconform.NewSchemaRefresh()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, refresh.Close()) })

	err = client.PrecacheSchemas(t.Context(), []byte(widget), refresh.ValidationOptions(opts))
	require.ErrorContains(t, err, refusedReason)
	requireRequests(t, catalog, 0, "catalog")
}

// An unreadable name must not hide a resource in a list from its schema, or from the exclusions.
func TestListItemWithAnUnreadableNameIsStillChecked(t *testing.T) {
	t.Parallel()

	catalog, client, opts := newSuppliedAndCatalog(t, http.StatusNotFound)
	catalog.answer(http.StatusOK, invalidWidget)

	list := []byte("apiVersion: v1\nkind: List\nitems:\n" +
		"  - {apiVersion: example.com/v1, kind: Widget, metadata: {name: [x]}}\n")

	require.ErrorContains(t,
		client.ValidateBytes(t.Context(), "a.yaml", list, opts), "missing property 'spec'",
	)

	opts.SkipKinds = []string{"Widget"}
	require.NoError(t, client.ValidateBytes(t.Context(), "a.yaml", list, opts))
}

// newReferencingLocation starts a location whose schema refers to a file that gets the status.
func newReferencingLocation(t *testing.T, status int, body string) (string, *atomic.Int32) {
	t.Helper()

	references := &atomic.Int32{}
	mux := http.NewServeMux()
	mux.HandleFunc("/widget.json", func(writer http.ResponseWriter, _ *http.Request) {
		_, _ = writer.Write([]byte(`{"allOf": [{"$ref": "common.json"}]}`))
	})
	mux.HandleFunc("/common.json", func(writer http.ResponseWriter, _ *http.Request) {
		references.Add(1)
		writer.WriteHeader(status)

		_, _ = writer.Write([]byte(body))
	})

	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)

	return server.URL + "/{{.ResourceKind}}.json", references
}

// The engine cannot use a schema when a part of it is refused, and then skips the resource.
func TestRefusedPartOfASchemaIsARefusal(t *testing.T) {
	t.Parallel()

	for name, status := range refusedStatuses() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			catalog, client, opts := newSuppliedAndCatalog(t, http.StatusNotFound)
			location, _ := newReferencingLocation(t, status, "")
			opts.SchemaLocations = []string{location}

			err := client.ValidateBytes(t.Context(), "a.yaml", []byte(widget), opts)
			require.ErrorContains(t, err, refusedReason)
			require.ErrorContains(t, err, "common.json")
			require.Empty(t, missingRecords(t, opts.CacheDirectory))

			catalog.answer(http.StatusOK, `{"type": "object"}`)
			require.NoError(t, client.ValidateBytes(t.Context(), "a.yaml", []byte(widget), opts))
		})
	}
}

func TestSchemaWithAReferenceIsUsed(t *testing.T) {
	t.Parallel()

	_, client, opts := newSuppliedAndCatalog(t, http.StatusNotFound)
	location, references := newReferencingLocation(t, http.StatusOK, invalidWidget)
	opts.SchemaLocations = []string{location}

	err := client.ValidateBytes(t.Context(), "a.yaml", []byte(widget), opts)
	require.ErrorContains(t, err, "missing property 'spec'")
	require.Equal(t, int32(1), references.Load())
}

// Each refused request takes seconds, so resources of one type share the answer in an attempt.
func TestRefusalIsAskedOncePerAttempt(t *testing.T) {
	t.Parallel()

	refusing, client := newSchemaCatalog(t)
	refusing.answer(http.StatusTooManyRequests, "")
	client.SetRetryConfig(2, time.Millisecond, time.Millisecond)

	three := []byte(widget + "---\n" + widget + "---\n" + widget)
	require.Error(t, client.ValidateBytes(t.Context(), "a.yaml", three, ignoreMissing(t.TempDir())))
	requireRequests(t, refusing, 2*downloadsPerAttempt, "catalog")
}

func TestMissingPartOfASchemaIsARefusal(t *testing.T) {
	t.Parallel()

	_, client, opts := newSuppliedAndCatalog(t, http.StatusNotFound)
	location, _ := newReferencingLocation(t, http.StatusNotFound, "")
	opts.SchemaLocations = []string{location}

	err := client.ValidateBytes(t.Context(), "a.yaml", []byte(widget), opts)
	require.ErrorContains(t, err, "schema could not be loaded")
	require.ErrorContains(t, err, "common.json")
}

// A server can answer with a file that is no schema, such as an error page.
func TestUnusableSchemaFailsUntilItIsRepaired(t *testing.T) {
	t.Parallel()

	for name, body := range map[string]string{
		"web page":         "<html></html>",
		"cut off":          `{"required": ["sp`,
		"null":             "null",
		"invalid":          `{"type": 5}`,
		"broken reference": `{"allOf": [{"$ref": "#/definitions/none"}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			catalog, client := newSchemaCatalog(t)
			catalog.answer(http.StatusOK, body)

			opts := ignoreMissing(t.TempDir())
			for range 2 {
				err := client.ValidateBytes(t.Context(), "a.yaml", []byte(widget), opts)
				require.ErrorContains(t, err, "schema could not be loaded")
				require.ErrorContains(t, err, "/example.com/widget_v1.json")
			}

			// The broken answer is not kept.
			catalog.answer(http.StatusOK, `{"type": "object"}`)
			require.NoError(t, client.ValidateBytes(t.Context(), "a.yaml", []byte(widget), opts))
		})
	}
}

func TestUnusablePartOfASchemaIsNotKept(t *testing.T) {
	t.Parallel()

	for name, body := range map[string]string{
		"web page":    "<html></html>",
		"invalid":     `{"type": 5}`,
		"bad pattern": `{"pattern": "("}`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			_, client, opts := newSuppliedAndCatalog(t, http.StatusNotFound)
			location, references := newReferencingLocation(t, http.StatusOK, body)
			opts.SchemaLocations = []string{location}

			for range 2 {
				err := client.ValidateBytes(t.Context(), "a.yaml", []byte(widget), opts)
				require.ErrorContains(t, err, "schema could not be loaded")
			}

			require.Equal(t, int32(2), references.Load())
		})
	}
}

// Separate clients that share one cache stand in for separate KSail runs. One can remove a broken
// answer while another is still judging it.
func TestUnusableSchemaFailsInRunsThatShareACache(t *testing.T) {
	t.Parallel()

	const runs = 8

	catalog, first := newSchemaCatalog(t)
	catalog.answer(http.StatusOK, "<html></html>")

	var passed atomic.Int32

	for range 100 {
		directory := t.TempDir()

		var group sync.WaitGroup
		for range runs {
			group.Go(func() {
				client := kubeconform.NewClient()
				client.SetRetryConfig(1, time.Millisecond, time.Millisecond)
				client.SetCatalogBaseURL(first.CatalogBaseURL())

				err := client.ValidateBytes(
					t.Context(), "a.yaml", []byte(widget), ignoreMissing(directory),
				)
				if err == nil {
					passed.Add(1)
				}
			})
		}

		group.Wait()
	}

	require.Zero(t, passed.Load(), "validations that passed unchecked")
}

// A download can hang. A cancelled validation must not wait for it.
func TestCancelledValidationStopsWaitingForASchema(t *testing.T) {
	t.Parallel()

	for name, validate := range map[string]func(
		context.Context, *kubeconform.Client, *kubeconform.ValidationOptions,
	) error{
		"validate": func(
			ctx context.Context, client *kubeconform.Client, opts *kubeconform.ValidationOptions,
		) error {
			return client.ValidateBytes(ctx, "a.yaml", []byte(widget), opts)
		},
		"precache": func(
			ctx context.Context, client *kubeconform.Client, opts *kubeconform.ValidationOptions,
		) error {
			return client.PrecacheSchemas(ctx, []byte(widget), opts)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			ctx, cancel := context.WithCancel(t.Context())
			release := make(chan struct{})

			server := httptest.NewServer(http.HandlerFunc(
				func(http.ResponseWriter, *http.Request) {
					cancel()
					<-release
				},
			))
			t.Cleanup(server.Close)
			t.Cleanup(func() { close(release) })

			client := kubeconform.NewClient()
			client.SetCatalogBaseURL(server.URL + "/")

			done := make(chan error, 1)
			go func() { done <- validate(ctx, client, ignoreMissing(t.TempDir())) }()

			select {
			case err := <-done:
				require.ErrorIs(t, err, context.Canceled)
			case <-time.After(10 * time.Second):
				t.Fatal("still waiting for the schema")
			}
		})
	}
}

// Other schemas can need the files that a broken schema refers to, so those stay in the cache.
func TestBrokenSchemaKeepsTheFilesItRefersTo(t *testing.T) {
	t.Parallel()

	var schemas, references atomic.Int32

	mux := http.NewServeMux()
	mux.HandleFunc("/widget.json", func(writer http.ResponseWriter, _ *http.Request) {
		schemas.Add(1)

		_, _ = writer.Write([]byte(
			`{"allOf": [{"$ref": "common.json"}, {"$ref": "#/definitions/none"}]}`,
		))
	})
	mux.HandleFunc("/common.json", func(writer http.ResponseWriter, _ *http.Request) {
		references.Add(1)

		_, _ = writer.Write([]byte(`{"type": "object"}`))
	})

	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)

	_, client, opts := newSuppliedAndCatalog(t, http.StatusNotFound)
	opts.SchemaLocations = []string{server.URL + "/{{.ResourceKind}}.json"}

	for range 2 {
		err := client.ValidateBytes(t.Context(), "a.yaml", []byte(widget), opts)
		require.ErrorContains(t, err, "schema could not be loaded")
	}

	require.Equal(t, int32(2), schemas.Load(), "the broken schema")
	require.Equal(t, int32(1), references.Load(), "the file it refers to")
}

// A schema can name a part that the other file lacks. Either file can be the wrong one, so the
// repair of either has to be seen.
func TestReferenceToAMissingPartIsLoadedAgain(t *testing.T) {
	t.Parallel()

	const (
		whole    = `{"type": "object"}`
		withPart = `{"definitions": {"part": {"id": "#part", "type": "object"}}}`
	)

	for name, reference := range map[string]string{
		"pointer": "common.json#/definitions/part",
		"anchor":  "common.json#part",
	} {
		for repaired, body := range map[string]string{"widget": whole, "common": withPart} {
			t.Run(name+" "+repaired, func(t *testing.T) {
				t.Parallel()

				var files sync.Map

				files.Store("widget", `{"allOf": [{"$ref": "`+reference+`"}]}`)
				files.Store("common", whole)

				handler := http.NewServeMux()
				for _, file := range []string{"widget", "common"} {
					handler.HandleFunc(
						"/"+file+".json",
						func(writer http.ResponseWriter, _ *http.Request) {
							content, _ := files.Load(file)
							answer, _ := content.(string)
							_, _ = writer.Write([]byte(answer))
						},
					)
				}

				server := httptest.NewServer(handler)
				t.Cleanup(server.Close)

				_, client, opts := newSuppliedAndCatalog(t, http.StatusNotFound)
				opts.SchemaLocations = []string{server.URL + "/{{.ResourceKind}}.json"}

				err := client.ValidateBytes(t.Context(), "a.yaml", []byte(widget), opts)
				require.ErrorContains(t, err, "schema could not be loaded")

				files.Store(repaired, body)
				require.NoError(
					t,
					client.ValidateBytes(t.Context(), "a.yaml", []byte(widget), opts),
				)
			})
		}
	}
}

// The file in the middle can be the wrong one: the widget refers to a list, and the list asks for a
// part that the common file lacks. A file that asks for another part stays in the cache.
func TestRepairedFileInAChainIsLoadedAgain(t *testing.T) {
	t.Parallel()

	for name, reference := range map[string]string{
		"pointer": "common.json#/definitions/a~1part%20b",
		"anchor":  "common.json#part",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			var (
				list, others atomic.Int32
				repaired     atomic.Bool
			)

			answer := func(body string) http.HandlerFunc {
				return func(writer http.ResponseWriter, _ *http.Request) {
					_, _ = writer.Write([]byte(body))
				}
			}

			mux := http.NewServeMux()
			mux.HandleFunc("/widget.json", answer(
				`{"allOf": [{"$ref": "other.json"}, {"$ref": "list.json"}]}`,
			))
			mux.HandleFunc("/common.json", answer(`{"definitions": {"whole": {"type": "object"}}}`))
			mux.HandleFunc("/other.json", func(writer http.ResponseWriter, request *http.Request) {
				others.Add(1)
				answer(`{"$ref": "common.json#/definitions/whole"}`)(writer, request)
			})
			mux.HandleFunc("/list.json", func(writer http.ResponseWriter, request *http.Request) {
				list.Add(1)

				if repaired.Load() {
					answer(`{"type": "object"}`)(writer, request)

					return
				}

				answer(
					`{"properties": {"spec": {"items": [{"$ref": "`+reference+`"}]}}}`,
				)(
					writer,
					request,
				)
			})

			server := httptest.NewServer(mux)
			t.Cleanup(server.Close)

			_, client, opts := newSuppliedAndCatalog(t, http.StatusNotFound)
			opts.SchemaLocations = []string{server.URL + "/{{.ResourceKind}}.json"}

			err := client.ValidateBytes(t.Context(), "a.yaml", []byte(widget), opts)
			require.ErrorContains(t, err, "schema could not be loaded")

			repaired.Store(true)
			require.NoError(t, client.ValidateBytes(t.Context(), "a.yaml", []byte(widget), opts))
			require.Equal(t, int32(2), list.Load(), "the file in the middle")
			require.Equal(t, int32(1), others.Load(), "the file that asks for another part")
		})
	}
}

// A cancelled validation must not start downloads that go on after it returned.
func TestCancelledValidationAsksNoFurtherLocation(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(t.Context())
	release := make(chan struct{})

	first := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		cancel()
		<-release
	}))
	t.Cleanup(first.Close)
	t.Cleanup(func() { close(release) })

	var asked atomic.Int32

	second := httptest.NewServer(http.HandlerFunc(
		func(writer http.ResponseWriter, _ *http.Request) {
			asked.Add(1)

			_, _ = writer.Write([]byte(`{"type": "object"}`))
		},
	))
	t.Cleanup(second.Close)

	client := kubeconform.NewClient()
	client.SetCatalogBaseURL(second.URL + "/")

	opts := ignoreMissing(t.TempDir())
	opts.SchemaLocations = []string{first.URL + "/{{.ResourceKind}}.json"}

	err := client.ValidateBytes(ctx, "a.yaml", []byte(widget), opts)
	require.ErrorIs(t, err, context.Canceled)
	require.Never(t, func() bool { return asked.Load() > 0 }, time.Second, 10*time.Millisecond)
}
