package bootstrapassets_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/svc/installer/bootstrapassets"
	"github.com/stretchr/testify/require"
)

func TestWithDirectoryCanonicalizesRoot(t *testing.T) {
	t.Parallel()

	parent := t.TempDir()
	assets := filepath.Join(parent, "assets")
	require.NoError(t, os.Mkdir(assets, 0o700))
	canonical, err := filepath.EvalSymlinks(assets)
	require.NoError(t, err)

	rootAlias := filepath.Join(t.TempDir(), "asset-link")
	require.NoError(t, os.Symlink(assets, rootAlias))
	parentAlias := filepath.Join(t.TempDir(), "parent-link")
	require.NoError(t, os.Symlink(parent, parentAlias))

	for name, path := range map[string]string{
		"directory directly": assets,
		"linked directory":   rootAlias,
		"linked parent":      filepath.Join(parentAlias, "assets"),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			ctx, err := bootstrapassets.WithDirectory(t.Context(), path)
			require.NoError(t, err)
			require.Equal(t, filepath.Join(canonical, bootstrapassets.CiliumChart),
				bootstrapassets.Path(ctx, bootstrapassets.CiliumChart))
		})
	}
}
