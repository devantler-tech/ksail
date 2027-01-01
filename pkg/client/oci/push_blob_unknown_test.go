package oci_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/devantler-tech/ksail/v7/pkg/client/oci"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// GHCR has refused a manifest because it didn't know a blob that KSail had uploaded a moment
// before. The next attempt gets through, so the push must not fail.
func TestPushWithRetry_UploadedBlobUnknownIsRetried(t *testing.T) {
	t.Parallel()

	var manifests atomic.Int32

	backend := registry.New()
	server := httptest.NewServer(http.HandlerFunc(
		func(writer http.ResponseWriter, request *http.Request) {
			if request.Method == http.MethodPut &&
				strings.Contains(request.URL.Path, "/manifests/") &&
				manifests.Add(1) == 1 {
				writer.Header().Set("Content-Type", "application/json")
				writer.WriteHeader(http.StatusNotFound)
				_, _ = writer.Write([]byte(
					`{"errors":[{"code":"MANIFEST_BLOB_UNKNOWN","message":"blob unknown to registry"}]}`,
				))

				return
			}

			backend.ServeHTTP(writer, request)
		},
	))
	t.Cleanup(server.Close)

	ref, err := name.ParseReference(
		strings.TrimPrefix(server.URL, "http://")+"/org/repo:latest", name.Insecure,
	)
	require.NoError(t, err)

	img, err := random.Image(64, 1)
	require.NoError(t, err)

	require.NoError(t, oci.PushWithRetry(t.Context(), ref, img, nil, remote.Write))

	_, err = remote.Head(ref)
	require.NoError(t, err, "the pushed image must be readable afterwards")
}

func TestPushWithRetry_PersistentUploadedBlobUnknownExhaustsAttempts(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		request, err := http.NewRequestWithContext(t.Context(), http.MethodPut, manifestPutURL, nil)
		require.NoError(t, err)

		registryErr := &transport.Error{
			StatusCode: http.StatusNotFound,
			Request:    request,
			Errors: []transport.Diagnostic{{
				Code:    transport.ManifestBlobUnknownErrorCode,
				Message: "blob unknown to registry",
			}},
		}

		var callCount atomic.Int32

		push := mockPushFn(&callCount, []error{registryErr})
		ref, err := name.ParseReference("ghcr.io/org/repo:latest")
		require.NoError(t, err)

		started := time.Now()
		err = oci.PushWithRetry(t.Context(), ref, nil, nil, push)

		require.ErrorIs(t, err, registryErr)
		assert.Contains(t, err.Error(), "push failed after 3 attempts")
		assert.Contains(t, err.Error(), "MANIFEST_BLOB_UNKNOWN: blob unknown to registry")
		assert.Equal(t, int32(3), callCount.Load())
		assert.Equal(t, (2+4)*time.Second, time.Since(started))
	})
}
