package vclusterprovisioner

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
	loftlog "github.com/loft-sh/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testLayers = 12

// imageWithOneFilePerLayer has several layers, because vCluster's own download crashed on those (#9519).
func imageWithOneFilePerLayer(t *testing.T) v1.Image {
	t.Helper()

	image := empty.Image

	for number := range testLayers {
		var content bytes.Buffer

		writer := tar.NewWriter(&content)
		body := []byte("layer " + strconv.Itoa(number))
		require.NoError(t, writer.WriteHeader(&tar.Header{
			Name: "kubernetes/file-" + strconv.Itoa(number), Mode: 0o755, Size: int64(len(body)),
		}))

		_, err := writer.Write(body)
		require.NoError(t, err)
		require.NoError(t, writer.Close())

		layer, err := tarball.LayerFromOpener(func() (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader(content.Bytes())), nil
		})
		require.NoError(t, err)

		image, err = mutate.AppendLayers(image, layer)
		require.NoError(t, err)
	}

	return image
}

func TestNodeImageIsDownloadedOnce(t *testing.T) {
	t.Parallel()

	var requests atomic.Int32

	handler := registry.New()
	server := httptest.NewServer(http.HandlerFunc(
		func(writer http.ResponseWriter, request *http.Request) {
			requests.Add(1)
			handler.ServeHTTP(writer, request)
		},
	))
	t.Cleanup(server.Close)

	ref, err := name.ParseReference(
		strings.TrimPrefix(server.URL, "http://") + "/kubernetes:v1-full",
	)
	require.NoError(t, err)
	require.NoError(t, remote.Write(ref, imageWithOneFilePerLayer(t)))

	image := nodeImages(filepath.Join(t.TempDir(), "config.json"), "v1", "0")[0]
	image.reference = ref.String()

	require.NoError(t, downloadNodeImage(t.Context(), image, loftlog.Discard))

	for number := range testLayers {
		body, readErr := os.ReadFile(filepath.Join(image.folder, "file-"+strconv.Itoa(number)))
		require.NoError(t, readErr)
		assert.Equal(t, "layer "+strconv.Itoa(number), string(body))
	}

	afterFirst := requests.Load()

	require.NoError(t, downloadNodeImage(t.Context(), image, loftlog.Discard))
	assert.Equal(t, afterFirst, requests.Load(), "an image that is there is not downloaded again")
}

// vCluster takes a folder that exists for a complete one, so a failed download must not leave it.
func TestFailedDownloadLeavesNoFolder(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(registry.New())
	t.Cleanup(server.Close)

	image := nodeImages(filepath.Join(t.TempDir(), "config.json"), "v1", "0")[0]
	image.reference = strings.TrimPrefix(server.URL, "http://") + "/missing:v1-full"

	require.Error(t, downloadNodeImage(t.Context(), image, loftlog.Discard))
	assert.NoDirExists(t, image.folder)
}

func TestNodeImagesGoWhereVClusterLooks(t *testing.T) {
	t.Parallel()

	images := nodeImages(filepath.Join("home", ".vcluster", "config.json"), "v1.36.0", "0.38.1")

	require.Len(t, images, 2)
	assert.Equal(t, "ghcr.io/loft-sh/kubernetes:v1.36.0-full", images[0].reference)
	assert.Equal(t,
		filepath.Join("home", ".vcluster", "docker", "kubernetes", "v1.36.0"), images[0].folder)
	assert.Equal(t, "ghcr.io/loft-sh/vcluster-pro:0.38.1", images[1].reference)
	assert.Equal(t,
		filepath.Join("home", ".vcluster", "docker", "vcluster", "0.38.1"), images[1].folder)
}

var (
	errDownloadPasses  = errors.New("read tcp: i/o timeout")
	errDownloadRefused = errors.New("manifest unknown")
)

func TestDownloadIsTriedAgainOnlyWhenTheErrorMayPass(t *testing.T) {
	t.Parallel()

	images := nodeImages("config.json", "v1", "0")

	for name, testCase := range map[string]struct {
		firstError error
		calls      int
		wantErr    error
	}{
		"passes on the second attempt": {firstError: errDownloadPasses, calls: 3},
		"stops at a lasting error": {
			firstError: errDownloadRefused, calls: 1, wantErr: errDownloadRefused,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			calls := 0
			err := downloadNodeImages(t.Context(), images, loftlog.Discard, time.Millisecond,
				func(context.Context, nodeImage, loftlog.Logger) error {
					calls++
					if calls == 1 {
						return testCase.firstError
					}

					return nil
				})

			require.ErrorIs(t, err, testCase.wantErr)
			assert.Equal(t, testCase.calls, calls)
		})
	}
}
