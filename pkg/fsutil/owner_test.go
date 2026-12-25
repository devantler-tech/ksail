package fsutil_test

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/fsutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var errWrite = errors.New("write failed")

type replacementOwnerCase struct {
	sudoUID string
	folder  fsutil.FileOwner
	file    *fsutil.FileOwner
	want    *fsutil.FileOwner
}

func replacementOwnerCases() map[string]replacementOwnerCase {
	root := fsutil.FileOwner{}
	anna := fsutil.FileOwner{UID: 1000, GID: 1000}

	return map[string]replacementOwnerCase{
		"with sudo, your file stays yours": {
			sudoUID: "1000",
			folder:  anna,
			file:    &fsutil.FileOwner{UID: 1000, GID: 50, IsFile: true},
			want:    &fsutil.FileOwner{UID: 1000, GID: 50},
		},
		"with sudo, your file in a shared folder stays yours": {
			sudoUID: "1000",
			folder:  root,
			file:    &fsutil.FileOwner{UID: 1000, GID: 1000, IsFile: true},
			want:    &anna,
		},
		"without sudo, a replaced file goes to root": {
			folder: anna,
			file:   &fsutil.FileOwner{UID: 1000, GID: 1000, IsFile: true},
		},
		"a file that someone else placed in a shared folder goes to root": {
			sudoUID: "1000",
			folder:  root,
			file:    &fsutil.FileOwner{UID: 1001, GID: 1001, IsFile: true},
		},
		"a file that someone else placed in a folder of their own goes to root": {
			sudoUID: "1000",
			folder:  fsutil.FileOwner{UID: 1001, GID: 1001},
			file:    &fsutil.FileOwner{UID: 1001, GID: 1001, IsFile: true},
		},
		"with sudo, a file of someone else in your folder becomes yours": {
			sudoUID: "1000",
			folder:  anna,
			file:    &fsutil.FileOwner{UID: 1001, GID: 1001, IsFile: true},
			want:    &anna,
		},
		"with sudo, a file of root in your folder becomes yours": {
			sudoUID: "1000",
			folder:  anna,
			file:    &fsutil.FileOwner{IsFile: true},
			want:    &anna,
		},
		"a link does not pass on its owner": {
			sudoUID: "1000",
			folder:  root,
			file:    &fsutil.FileOwner{UID: 1000, GID: 1000},
		},
		"with sudo, a new file in your folder is yours": {
			sudoUID: "1000",
			folder:  anna,
			want:    &anna,
		},
		"a new file in a folder of someone else belongs to root": {
			sudoUID: "1000",
			folder:  fsutil.FileOwner{UID: 1001, GID: 1001},
		},
		"without sudo, a new file belongs to root": {folder: anna},
	}
}

func TestReplacementOwner(t *testing.T) {
	t.Parallel()

	for name, testCase := range replacementOwnerCases() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			folder := filepath.Join("home", ".kube")
			file := filepath.Join(folder, "config")
			owners := map[string]fsutil.FileOwner{folder: testCase.folder}

			if testCase.file != nil {
				owners[file] = *testCase.file
			}

			got, chosen := fsutil.ReplacementOwner(file, testCase.sudoUID, owners)

			if testCase.want == nil {
				assert.False(t, chosen)

				return
			}

			assert.True(t, chosen)
			assert.Equal(t, *testCase.want, got)
		})
	}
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
	assert.Equal(t, os.Getuid(), owner.UID)
	assert.False(t, owner.IsFile)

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

func TestWithOwnerReturnsTheErrorOfTheWrite(t *testing.T) {
	t.Parallel()

	file := filepath.Join(t.TempDir(), "config")

	require.NoError(
		t,
		fsutil.WithOwner(file, func() error { return os.WriteFile(file, nil, 0o600) }),
	)
	require.FileExists(t, file)
	require.ErrorIs(t, fsutil.WithOwner(file, func() error { return errWrite }), errWrite)
}

// TestFilesWrittenAsRoot needs root, so it only runs in a container:
//
//	docker run --rm -v "$PWD":/src -w /src golang go test ./pkg/fsutil -run AsRoot -v
func TestFilesWrittenAsRoot(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}

	t.Setenv("SUDO_UID", "1000")

	write := func(path string) error { return fsutil.AtomicWriteFile(path, []byte("x"), 0o600) }
	assertOwner := func(uid int, path string) {
		t.Helper()

		owner, found := fsutil.OwnerOf(path)
		require.True(t, found, path)
		assert.Equal(t, uid, owner.UID, path)
	}

	home, shared := t.TempDir(), t.TempDir()
	require.NoError(t, os.Chown(home, 1000, 1000))

	// Written by KSail.
	config := filepath.Join(home, ".kube", "config")
	require.NoError(t, fsutil.MkdirAll(filepath.Dir(config), 0o700))
	require.NoError(t, write(config))
	assertOwner(1000, filepath.Dir(config))
	assertOwner(1000, config)
	require.NoError(t, write(config))
	assertOwner(1000, config)

	// Written by a library.
	other := filepath.Join(home, "new", "config")
	require.NoError(
		t,
		fsutil.WithOwner(other, func() error { return os.WriteFile(other, nil, 0o600) }),
	)
	assertOwner(1000, filepath.Dir(other))
	assertOwner(1000, other)

	// Placed by someone else in a shared folder, and in a folder of their own.
	theirs := filepath.Join(shared, "theirs")
	require.NoError(t, os.Mkdir(theirs, 0o700))
	require.NoError(t, os.Chown(theirs, 1001, 1001))

	for _, folder := range []string{shared, theirs} {
		placed := filepath.Join(folder, "config")
		require.NoError(t, os.WriteFile(placed, nil, 0o600))
		require.NoError(t, os.Chown(placed, 1001, 1001))
		require.NoError(t, write(placed))
		assertOwner(0, placed)
	}

	// A second name for a file elsewhere on the system.
	system, link := filepath.Join(shared, "system"), filepath.Join(home, "link")
	require.NoError(t, os.WriteFile(system, nil, 0o600))
	require.NoError(t, os.Link(system, link))
	require.NoError(t, fsutil.WithOwner(link, func() error { return nil }))
	assertOwner(0, system)
}
