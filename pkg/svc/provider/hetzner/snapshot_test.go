package hetzner_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/url"
	"sync/atomic"
	"testing"

	"github.com/apricote/hcloud-upload-image/hcloudimages"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provider/hetzner"
	hcloudtest "github.com/hetznercloud/hcloud-go/v2/hcloud"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// mockUploader is a test-only snapshotUploader that returns a canned result.
type mockUploader struct {
	image  *hcloudtest.Image
	err    error
	called bool
}

func (m *mockUploader) Upload(
	_ context.Context, _ hcloudimages.UploadOptions,
) (*hcloudtest.Image, error) {
	m.called = true

	return m.image, m.err
}

// hcloudImageListResponse mirrors the Hetzner API response schema for image listing.
type hcloudImageListResponse struct {
	Images []hcloudImageSchema `json:"images"`
}

type hcloudImageSchema struct {
	ID     int64             `json:"id"`
	Name   *string           `json:"name"`
	Labels map[string]string `json:"labels"`
	Type   string            `json:"type"`
	Status string            `json:"status"`
}

// errServerQuotaExceeded is a static sentinel used in uploader-error tests.
var errServerQuotaExceeded = errors.New("server quota exceeded")

// newTestHcloudClient creates an hcloud.Client pointing at a test HTTP server.
func newTestHcloudClient(t *testing.T, serverURL string) *hcloudtest.Client {
	t.Helper()

	defaultTransport, ok := http.DefaultTransport.(*http.Transport)
	require.True(t, ok, "the default HTTP transport must support cloning")

	transport := defaultTransport.Clone()
	t.Cleanup(transport.CloseIdleConnections)

	return hcloudtest.NewClient(
		hcloudtest.WithToken("test-token"),
		hcloudtest.WithEndpoint(serverURL),
		hcloudtest.WithHTTPClient(&http.Client{Transport: transport}),
	)
}

// Test clients must own their pools while retaining keep-alive within each client.
// This test runs alone because parallel httptest cleanup closes the global pool.
//
//nolint:paralleltest // The regression observes ownership of process-global idle connections.
func TestNewTestHcloudClientIsolatesConnectionPools(t *testing.T) {
	server := httptest.NewServer(
		http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			assert.Equal(t, http.MethodGet, request.Method)
			assert.Equal(t, "/images", request.URL.Path)
			writer.Header().Set("Content-Type", "application/json")
			_, _ = writer.Write([]byte(`{"images":[{"id":10}]}`))
		}),
	)
	t.Cleanup(server.Close)

	firstClient := newTestHcloudClient(t, server.URL)
	secondClient := newTestHcloudClient(t, server.URL)

	listImages := func(client *hcloudtest.Client) bool {
		var connection atomic.Pointer[httptrace.GotConnInfo]

		ctx := httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{
			GotConn: func(info httptrace.GotConnInfo) {
				connection.Store(&info)
			},
		})

		images, _, err := client.Image.List(ctx, hcloudtest.ImageListOpts{})
		require.NoError(t, err)
		require.Len(t, images, 1)
		assert.Equal(t, int64(10), images[0].ID)

		info := connection.Load()
		require.NotNil(t, info, "the SDK request must acquire an HTTP connection")

		return info.Reused
	}

	assert.False(t, listImages(firstClient), "the first request must establish a connection")
	assert.True(t, listImages(firstClient), "one client must reuse its own idle connection")
	assert.False(
		t,
		listImages(secondClient),
		"independent clients must not share an idle connection",
	)
	assert.True(t, listImages(secondClient), "the second client must reuse its own idle connection")
}

func marshalJSON(t *testing.T, v any) []byte {
	t.Helper()

	data, err := json.Marshal(v)
	require.NoError(t, err)

	return data
}

func TestSnapshotManager_EnsureTalosSnapshot_ExistingFound(t *testing.T) {
	t.Parallel()

	const (
		clusterName = "test-cluster"
		version     = "v1.9.0"
		schematic   = "abc123"
		imageID     = int64(42)
	)

	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	mux.HandleFunc("/images", func(responseWriter http.ResponseWriter, _ *http.Request) {
		responseWriter.Header().Set("Content-Type", "application/json")

		resp := hcloudImageListResponse{
			Images: []hcloudImageSchema{
				{
					ID: imageID,
					Labels: map[string]string{
						"ksail.io/talos-version":   version,
						"ksail.io/talos-schematic": schematic,
						"ksail.io/cluster":         clusterName,
					},
					Type:   "snapshot",
					Status: "available",
				},
			},
		}
		_, _ = responseWriter.Write(marshalJSON(t, resp))
	})

	client := newTestHcloudClient(t, srv.URL)
	uploader := &mockUploader{}

	var logBuf bytes.Buffer

	sm := hetzner.NewSnapshotManagerWithUploaderForTest(client, uploader, &logBuf)

	gotID, err := sm.EnsureTalosSnapshot(context.Background(), clusterName, version, schematic, nil)

	require.NoError(t, err)
	assert.Equal(t, imageID, gotID)
	// The uploader must not have been invoked when an existing snapshot was found.
	assert.False(t, uploader.called)
	assert.Contains(t, logBuf.String(), "Found existing Talos snapshot")
}

func TestSnapshotManager_EnsureTalosSnapshot_BuildsNew(t *testing.T) {
	t.Parallel()

	const (
		clusterName = "new-cluster"
		version     = "1.9.0" // without "v" prefix — must be normalized
		schematic   = "def456"
		builtID     = int64(99)
	)

	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	// No images exist yet.
	mux.HandleFunc("/images", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(marshalJSON(t, hcloudImageListResponse{Images: []hcloudImageSchema{}}))
	})

	client := newTestHcloudClient(t, srv.URL)
	uploader := &mockUploader{
		image: &hcloudtest.Image{ID: builtID},
	}

	var logBuf bytes.Buffer

	sm := hetzner.NewSnapshotManagerWithUploaderForTest(client, uploader, &logBuf)

	gotID, err := sm.EnsureTalosSnapshot(context.Background(), clusterName, version, schematic, nil)

	require.NoError(t, err)
	assert.Equal(t, builtID, gotID)
	assert.Contains(t, logBuf.String(), "Building Talos snapshot")
	assert.Contains(t, logBuf.String(), "snapshot built")
}

func TestSnapshotManager_EnsureTalosSnapshot_UploaderError(t *testing.T) {
	t.Parallel()

	const (
		clusterName = "err-cluster"
		version     = "v1.9.0"
		schematic   = "ghi789"
	)

	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	mux.HandleFunc("/images", func(responseWriter http.ResponseWriter, _ *http.Request) {
		responseWriter.Header().Set("Content-Type", "application/json")
		_, _ = responseWriter.Write(
			marshalJSON(t, hcloudImageListResponse{Images: []hcloudImageSchema{}}),
		)
	})

	client := newTestHcloudClient(t, srv.URL)
	uploader := &mockUploader{err: errServerQuotaExceeded}

	var logBuf bytes.Buffer

	sm := hetzner.NewSnapshotManagerWithUploaderForTest(client, uploader, &logBuf)

	_, err := sm.EnsureTalosSnapshot(context.Background(), clusterName, version, schematic, nil)

	require.Error(t, err)
	require.ErrorIs(t, err, hetzner.ErrSnapshotBuildFailed)
	assert.ErrorIs(t, err, errServerQuotaExceeded)
}

// registerDeleteTestHandlers wires the Hetzner mock endpoints for snapshot delete tests.
func registerDeleteTestHandlers(
	t *testing.T,
	mux *http.ServeMux,
	clusterName string,
	deletedIDs chan<- int64,
) {
	t.Helper()

	mux.HandleFunc("/images", func(responseWriter http.ResponseWriter, _ *http.Request) {
		responseWriter.Header().Set("Content-Type", "application/json")

		resp := hcloudImageListResponse{
			Images: []hcloudImageSchema{
				{
					ID:     10,
					Type:   "snapshot",
					Status: "available",
					Labels: map[string]string{"ksail.io/cluster": clusterName},
				},
				{
					ID:     11,
					Type:   "snapshot",
					Status: "available",
					Labels: map[string]string{"ksail.io/cluster": clusterName},
				},
			},
		}
		_, _ = responseWriter.Write(marshalJSON(t, resp))
	})

	mux.HandleFunc("/images/10", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			deletedIDs <- 10

			w.WriteHeader(http.StatusNoContent)
		}
	})

	mux.HandleFunc("/images/11", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			deletedIDs <- 11

			w.WriteHeader(http.StatusNoContent)
		}
	})
}

func TestSnapshotManager_DeleteTalosSnapshots_DeletesImages(t *testing.T) {
	t.Parallel()

	const clusterName = "del-cluster"

	deletedIDs := make(chan int64, 2)
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	registerDeleteTestHandlers(t, mux, clusterName, deletedIDs)

	client := newTestHcloudClient(t, srv.URL)
	uploader := &mockUploader{}

	var logBuf bytes.Buffer

	sm := hetzner.NewSnapshotManagerWithUploaderForTest(client, uploader, &logBuf)

	err := sm.DeleteTalosSnapshots(context.Background(), clusterName)

	require.NoError(t, err)
	close(deletedIDs)

	var got []int64
	for id := range deletedIDs {
		got = append(got, id)
	}

	assert.ElementsMatch(t, []int64{10, 11}, got)
	assert.Contains(t, logBuf.String(), "Cleaning up 2 Talos snapshot(s)")
}

func TestSnapshotManager_DeleteTalosSnapshots_KeepsProtectedImage(t *testing.T) {
	t.Parallel()

	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	mux.HandleFunc("/images", func(responseWriter http.ResponseWriter, _ *http.Request) {
		responseWriter.Header().Set("Content-Type", "application/json")

		_, _ = responseWriter.Write([]byte(
			`{"images":[{"id":12,"type":"snapshot","status":"available","protection":{"delete":true}},` +
				`{"id":13,"type":"snapshot","status":"available","protection":{"delete":false}}]}`,
		))
	})

	var deleted atomic.Int64

	mux.HandleFunc("DELETE /images/{id}", func(writer http.ResponseWriter, r *http.Request) {
		if r.PathValue("id") != "13" {
			writer.WriteHeader(http.StatusForbidden)

			return
		}

		deleted.Add(1)
		writer.WriteHeader(http.StatusNoContent)
	})

	var logBuf bytes.Buffer

	sm := hetzner.NewSnapshotManagerWithUploaderForTest(
		newTestHcloudClient(t, srv.URL), &mockUploader{}, &logBuf,
	)

	require.NoError(t, sm.DeleteTalosSnapshots(t.Context(), "recovered"))
	assert.Equal(t, int64(1), deleted.Load())
	assert.Contains(t, logBuf.String(), "Kept protected snapshot 12")
}

func TestSnapshotManager_DeleteTalosSnapshots_NoOp(t *testing.T) {
	t.Parallel()

	const clusterName = "empty-cluster"

	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	mux.HandleFunc("/images", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(marshalJSON(t, hcloudImageListResponse{Images: []hcloudImageSchema{}}))
	})

	client := newTestHcloudClient(t, srv.URL)
	uploader := &mockUploader{}

	var logBuf bytes.Buffer

	sm := hetzner.NewSnapshotManagerWithUploaderForTest(client, uploader, &logBuf)

	err := sm.DeleteTalosSnapshots(context.Background(), clusterName)

	require.NoError(t, err)
	assert.Empty(t, logBuf.String())
}

func TestNewSnapshotManager(t *testing.T) {
	t.Parallel()

	client := hcloudtest.NewClient(hcloudtest.WithToken("test"))

	var logBuf bytes.Buffer

	sm := hetzner.NewSnapshotManager(client, &logBuf)

	require.NotNil(t, sm)
}

func TestNewSnapshotManager_NilLogWriter(t *testing.T) {
	t.Parallel()

	client := hcloudtest.NewClient(hcloudtest.WithToken("test"))

	sm := hetzner.NewSnapshotManager(client, nil)

	require.NotNil(t, sm)
}

// Compile-time check: EnsureTalosSnapshot URL template is valid.
func TestSnapshotManager_TalosImageURL(t *testing.T) {
	t.Parallel()

	rawURL := "https://factory.talos.dev/image/abc123/v1.9.0/hcloud-amd64.raw.xz"
	parsed, err := url.Parse(rawURL)

	require.NoError(t, err)
	assert.Equal(t, "factory.talos.dev", parsed.Host)
	assert.Equal(t, ".raw.xz", rawURL[len(rawURL)-7:])
}

func TestSnapshotManager_EnsureTalosSnapshot_SkipsNonAvailableSnapshot(t *testing.T) {
	t.Parallel()

	const (
		clusterName = "test-cluster"
		version     = "v1.9.0"
		schematic   = "abc123"
		builtID     = int64(77)
	)

	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	// Simulate a snapshot in "creating" state — must not be returned as usable.
	mux.HandleFunc("/images", func(responseWriter http.ResponseWriter, _ *http.Request) {
		responseWriter.Header().Set("Content-Type", "application/json")

		resp := hcloudImageListResponse{
			Images: []hcloudImageSchema{
				{
					ID:     42,
					Type:   "snapshot",
					Status: "creating",
					Labels: map[string]string{
						"ksail.io/talos-version":   version,
						"ksail.io/talos-schematic": schematic,
						"ksail.io/cluster":         clusterName,
					},
				},
			},
		}
		_, _ = responseWriter.Write(marshalJSON(t, resp))
	})

	client := newTestHcloudClient(t, srv.URL)
	uploader := &mockUploader{image: &hcloudtest.Image{ID: builtID}}

	var logBuf bytes.Buffer

	sm := hetzner.NewSnapshotManagerWithUploaderForTest(client, uploader, &logBuf)

	gotID, err := sm.EnsureTalosSnapshot(context.Background(), clusterName, version, schematic, nil)

	require.NoError(t, err)
	assert.Equal(t, builtID, gotID)
	assert.True(
		t,
		uploader.called,
		"Upload should have been called when existing snapshot is not available",
	)
}

func TestSnapshotManager_EnsureTalosSnapshot_SHA256SchematicID(t *testing.T) {
	t.Parallel()

	const (
		clusterName = "sha256-cluster"
		version     = "v1.12.4"
		// A real 64-char SHA256 schematic ID that exceeds Hetzner's 63-char label limit.
		schematic = "e187c9b90f773cd8c84e5a3265c5554ee787b2fe67b508d9f955e90e7ae8c96c"
		imageID   = int64(55)
	)

	truncatedSchematic := hetzner.SchematicLabelValue(schematic)

	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	mux.HandleFunc("/images", func(responseWriter http.ResponseWriter, r *http.Request) {
		responseWriter.Header().Set("Content-Type", "application/json")

		// Verify the label selector uses the truncated value.
		labelSelector := r.URL.Query().Get("label_selector")
		assert.Contains(t, labelSelector, truncatedSchematic)
		assert.NotContains(t, labelSelector, schematic)

		resp := hcloudImageListResponse{
			Images: []hcloudImageSchema{
				{
					ID: imageID,
					Labels: map[string]string{
						"ksail.io/talos-version":   version,
						"ksail.io/talos-schematic": truncatedSchematic,
						"ksail.io/cluster":         clusterName,
					},
					Type:   "snapshot",
					Status: "available",
				},
			},
		}
		_, _ = responseWriter.Write(marshalJSON(t, resp))
	})

	client := newTestHcloudClient(t, srv.URL)
	uploader := &mockUploader{}

	var logBuf bytes.Buffer

	sm := hetzner.NewSnapshotManagerWithUploaderForTest(client, uploader, &logBuf)

	gotID, err := sm.EnsureTalosSnapshot(context.Background(), clusterName, version, schematic, nil)

	require.NoError(t, err)
	assert.Equal(t, imageID, gotID)
	assert.False(t, uploader.called)
}

// errRegistrationFailed is a static sentinel used in before-build hook tests.
var errRegistrationFailed = errors.New("schematic registration failed")

func snapshotListServer(t *testing.T, images []hcloudImageSchema) *hcloudtest.Client {
	t.Helper()

	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	mux.HandleFunc("/images", func(responseWriter http.ResponseWriter, _ *http.Request) {
		responseWriter.Header().Set("Content-Type", "application/json")
		_, _ = responseWriter.Write(marshalJSON(t, hcloudImageListResponse{Images: images}))
	})

	return newTestHcloudClient(t, srv.URL)
}

const (
	hookCluster   = "hook-cluster"
	hookVersion   = "v1.9.0"
	hookSchematic = "jkl012"
)

type beforeBuildCase struct {
	name         string
	images       []hcloudImageSchema
	hookErr      error
	wantHook     int
	wantUploaded bool
	wantErr      error
}

func beforeBuildCases() []beforeBuildCase {
	existing := []hcloudImageSchema{{
		ID: 7,
		Labels: map[string]string{
			"ksail.io/talos-version":   hookVersion,
			"ksail.io/talos-schematic": hookSchematic,
			"ksail.io/cluster":         hookCluster,
		},
		Type:   "snapshot",
		Status: "available",
	}}

	return []beforeBuildCase{
		{name: "existing snapshot skips the hook", images: existing},
		{name: "build runs the hook first", wantHook: 1, wantUploaded: true},
		{
			name:     "hook failure stops the build",
			hookErr:  errRegistrationFailed,
			wantHook: 1,
			wantErr:  errRegistrationFailed,
		},
	}
}

// TestSnapshotManager_EnsureTalosSnapshot_BeforeBuild pins that the before-build hook
// (KSail registers its computed schematic there) runs only when a snapshot is built, and
// runs before the factory image is requested, so a failure leaves nothing half-built.
func TestSnapshotManager_EnsureTalosSnapshot_BeforeBuild(t *testing.T) {
	t.Parallel()

	for _, testCase := range beforeBuildCases() {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			uploader := &mockUploader{image: &hcloudtest.Image{ID: 99}}
			manager := hetzner.NewSnapshotManagerWithUploaderForTest(
				snapshotListServer(t, testCase.images), uploader, io.Discard,
			)

			hookCalls := 0
			hook := func(context.Context) error {
				hookCalls++

				assert.False(t, uploader.called, "the hook must run before the upload")

				return testCase.hookErr
			}

			_, err := manager.EnsureTalosSnapshot(
				context.Background(), hookCluster, hookVersion, hookSchematic, hook,
			)

			if testCase.wantErr != nil {
				require.ErrorIs(t, err, testCase.wantErr)
			} else {
				require.NoError(t, err)
			}

			assert.Equal(t, testCase.wantHook, hookCalls)
			assert.Equal(t, testCase.wantUploaded, uploader.called)
		})
	}
}
