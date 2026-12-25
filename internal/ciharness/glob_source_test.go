package ciharness_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/devantler-tech/ksail/v7/internal/moduleintegrity"
	"github.com/stretchr/testify/require"
)

// TestGlobCopyMatchesPublishedSource checks that the local glob module is the
// published v1.1.0 plus the two files KSail adds. The checksum is the one Go's
// checksum database records for that version, so no upstream file can change
// unnoticed.
func TestGlobCopyMatchesPublishedSource(t *testing.T) {
	t.Parallel()

	directory := filepath.Join("..", "..", "third_party", "glob")
	require.NoDirExists(t, filepath.Join(directory, ".github"),
		"archived upstream automation must remain separate from KSail's executable workflows")

	snapshot := filepath.Join(t.TempDir(), "upstream")
	require.NoError(t, os.CopyFS(snapshot, os.DirFS(directory)))

	for _, added := range []string{"KSail-PATCH.md", "ksail_compat.go"} {
		require.NoError(t, os.Remove(filepath.Join(snapshot, added)))
	}

	require.NoError(t, os.Rename(
		filepath.Join(snapshot, "upstream-github"), filepath.Join(snapshot, ".github"),
	))
	require.NoError(t, moduleintegrity.Verify(
		snapshot, "github.com/gobwas/glob@v1.1.0",
		"h1:CS8tIr7+5fu50N+tKsQy3osOU5jmhjHv0/ildcKAn2Q=",
	))
}
