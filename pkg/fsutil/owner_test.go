package fsutil_test

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/fsutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReplacementOwner(t *testing.T) {
	t.Parallel()

	const (
		folder = "/home/anna/.kube"
		file   = folder + "/config"
	)

	tests := map[string]struct {
		sudoUID string
		owners  map[string][2]int
		want    [2]int
		chosen  bool
	}{
		"an existing file keeps its owner": {
			sudoUID: "1000",
			owners:  map[string][2]int{folder: {1000, 1000}, file: {1001, 50}},
			want:    [2]int{1001, 50},
			chosen:  true,
		},
		"an existing file keeps its owner without sudo": {
			owners: map[string][2]int{folder: {0, 0}, file: {1000, 1000}},
			want:   [2]int{1000, 1000},
			chosen: true,
		},
		"a new file belongs to the user who ran sudo": {
			sudoUID: "1000",
			owners:  map[string][2]int{folder: {1000, 1000}},
			want:    [2]int{1000, 1000},
			chosen:  true,
		},
		"a new file in a folder of root belongs to root": {
			sudoUID: "1000",
			owners:  map[string][2]int{folder: {0, 0}},
		},
		"a new file in a folder of someone else belongs to root": {
			sudoUID: "1000",
			owners:  map[string][2]int{folder: {1001, 1001}},
		},
		"a new file without sudo belongs to root": {
			owners: map[string][2]int{folder: {1000, 1000}},
		},
	}

	for name, testCase := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			got, chosen := fsutil.ReplacementOwner(
				filepath.FromSlash(file), testCase.sudoUID, slashOwners(testCase.owners),
			)

			assert.Equal(t, testCase.chosen, chosen)
			assert.Equal(t, testCase.want, got)
		})
	}
}

// slashOwners writes the paths the way the current system does.
func slashOwners(owners map[string][2]int) map[string][2]int {
	converted := make(map[string][2]int, len(owners))
	for path, ids := range owners {
		converted[filepath.FromSlash(path)] = ids
	}

	return converted
}

func TestOwnerOf(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	owner, found := fsutil.OwnerOf(dir)

	if runtime.GOOS == "windows" {
		assert.False(t, found)

		return
	}

	require.True(t, found)
	assert.Equal(t, os.Getuid(), owner[0])

	_, found = fsutil.OwnerOf(filepath.Join(dir, "missing"))
	assert.False(t, found)
}

func TestMkdirAll(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	nested := filepath.Join(dir, "a", "b")

	require.NoError(t, fsutil.MkdirAll(nested, 0o700))
	require.DirExists(t, nested)
	require.NoError(t, fsutil.MkdirAll(nested, 0o700), "an existing directory is fine")

	file := filepath.Join(dir, "file")
	require.NoError(t, os.WriteFile(file, nil, 0o600))
	require.Error(t, fsutil.MkdirAll(filepath.Join(file, "c"), 0o700))
}
