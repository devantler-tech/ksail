package schemacache_test

import (
	"crypto/sha1" //nolint:gosec // Git names its objects by SHA-1.
	"encoding/hex"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/devantler-tech/ksail/v7/internal/testutil/schemacache"
	"github.com/devantler-tech/ksail/v7/pkg/client/kubeconform"
	"github.com/stretchr/testify/require"
)

// homeBefore is the home directory from before RunFunc replaced it.
//
//nolint:gochecknoglobals // Only TestMain runs before RunFunc.
var homeBefore string

func TestMain(m *testing.M) {
	homeBefore, _ = os.UserHomeDir()

	os.Exit(schemacache.RunFunc(m.Run))
}

// TestStoredSchemasMatchTheirObjectID proves that no copy differs from the object ID
// recorded in sources.txt. It does not ask upstream whether the record is right.
func TestStoredSchemasMatchTheirObjectID(t *testing.T) {
	t.Parallel()

	sources, err := schemacache.Sources()
	require.NoError(t, err)
	require.NotEmpty(t, sources)

	for _, source := range sources {
		schema, err := source.Read()
		require.NoError(t, err)

		object := append(fmt.Appendf(nil, "blob %d\x00", len(schema)), schema...)
		sum := sha1.Sum(object) //nolint:gosec // Git names its objects by SHA-1.
		require.Equal(t, source.Blob, hex.EncodeToString(sum[:]), source.File)
	}
}

func TestRunFuncUsesAThrowawayCache(t *testing.T) {
	t.Parallel()

	home, err := os.UserHomeDir()
	require.NoError(t, err)
	require.NotEqual(t, homeBefore, home)

	cache := kubeconform.DefaultSchemaCacheDir()
	require.True(t, strings.HasPrefix(cache, home+string(filepath.Separator)), cache)

	sources, err := schemacache.Sources()
	require.NoError(t, err)

	entries, err := os.ReadDir(cache)
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(entries), len(sources))
}

func TestRunFuncRefusesDownloads(t *testing.T) {
	t.Parallel()

	request, err := http.NewRequestWithContext(
		t.Context(), http.MethodGet, "https://raw.githubusercontent.com/", nil,
	)
	require.NoError(t, err)

	response, err := http.DefaultClient.Do(request)
	if err == nil {
		_ = response.Body.Close()
	}

	require.ErrorContains(t, err, "127.0.0.1:1")
}
