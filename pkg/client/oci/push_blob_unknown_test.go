package oci_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/client/oci"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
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
