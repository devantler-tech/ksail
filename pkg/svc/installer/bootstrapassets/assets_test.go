package bootstrapassets_test

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/fsutil"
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

func TestStageVerifiedUsesOnlyPinnedBytes(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	pins := writeAssetFixture(t, root)
	ctx, cleanup, err := bootstrapassets.StageVerified(t.Context(), root, pins)
	require.NoError(t, err)
	t.Cleanup(cleanup)

	cilium := bootstrapassets.Path(ctx, bootstrapassets.CiliumChart)
	require.NotEqual(t, root, filepath.Dir(cilium))
	require.NoError(
		t,
		os.WriteFile(filepath.Join(root, bootstrapassets.CiliumChart), []byte("changed"), 0o600),
	)

	data, err := fsutil.ReadFileSafe(filepath.Dir(cilium), cilium)
	require.NoError(t, err)
	require.Equal(t, "approved "+bootstrapassets.CiliumChart, string(data))

	// A second admission must refuse changed bytes, even when the file is still present.
	_, _, err = bootstrapassets.StageVerified(t.Context(), root, pins)
	require.ErrorContains(t, err, "SHA-256 or size mismatch for "+bootstrapassets.CiliumChart)
	cleanup()

	_, err = os.Stat(cilium)
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestStageVerifiedRequiresExactPinSet(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	pins := writeAssetFixture(t, root)

	for name, rejected := range map[string][]string{
		"missing":   pins[:3],
		"malformed": append([]string{"cilium.tgz=invalid"}, pins[1:]...),
		"duplicate": append([]string{pins[1]}, pins[1:]...),
		"unknown":   append([]string{fmt.Sprintf("elsewhere=%x", sha256.Sum256(nil))}, pins[1:]...),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			_, cleanup, err := bootstrapassets.StageVerified(t.Context(), root, rejected)
			require.Error(t, err)
			require.Nil(t, cleanup)
		})
	}
}

func writeAssetFixture(t *testing.T, root string) []string {
	t.Helper()

	names := []string{
		bootstrapassets.CiliumChart,
		bootstrapassets.GatewayCRDs,
		bootstrapassets.HetznerChart,
		bootstrapassets.HetznerResources,
	}
	pins := make([]string, 0, len(names))

	for _, file := range names {
		data := []byte("approved " + file)
		require.NoError(t, os.WriteFile(filepath.Join(root, file), data, 0o600))
		pins = append(pins, fmt.Sprintf("%s=%x", file, sha256.Sum256(data)))
	}

	return pins
}
