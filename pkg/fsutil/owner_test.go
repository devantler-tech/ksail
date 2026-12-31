package fsutil_test

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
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

// TestNewFileOwnerLooksBehindLinks checks that the owner comes from the folder behind a link.
func TestNewFileOwnerLooksBehindLinks(t *testing.T) {
	t.Parallel()

	if runtime.GOOS == "windows" || os.Getuid() == 0 {
		t.Skip("needs a user who does not own the root folder")
	}

	user, dir := strconv.Itoa(os.Getuid()), t.TempDir()
	system, own := filepath.Join(dir, "system"), filepath.Join(dir, "own")
	require.NoError(t, os.Symlink("/", system))
	require.NoError(t, os.Symlink(t.TempDir(), own))

	_, chosen := fsutil.NewFileOwner(filepath.Join(system, "new"), user)
	assert.False(t, chosen, "a link to a system folder")

	for _, folder := range []string{dir, own} {
		owner, chosen := fsutil.NewFileOwner(filepath.Join(folder, "new"), user)
		require.True(t, chosen, folder)
		assert.Equal(t, os.Getuid(), owner.UID)
	}
}

// TestIsOnlyEntry checks which files and folders can get another owner.
func TestIsOnlyEntry(t *testing.T) {
	t.Parallel()

	if runtime.GOOS == "windows" {
		t.Skip("files have no owner there")
	}

	dir, elsewhere := t.TempDir(), filepath.Join(t.TempDir(), "file")
	inDir := func(name string) string { return filepath.Join(dir, name) }

	require.NoError(t, os.Mkdir(inDir("folder"), 0o700))
	require.NoError(t, os.WriteFile(inDir("file"), nil, 0o600))
	require.NoError(t, os.Symlink("file", inDir("link")))
	require.NoError(t, os.WriteFile(elsewhere, nil, 0o600))
	require.NoError(t, os.Link(elsewhere, inDir("shared")))
	require.NoError(t, os.WriteFile(inDir("replaced"), nil, 0o600))

	replace := func() {
		assert.NoError(t, os.Remove(inDir("replaced")))
		assert.NoError(t, os.Link(elsewhere, inDir("replaced")))
	}

	for name, testCase := range map[string]struct {
		change func()
		want   bool
	}{
		"folder":   {want: true},
		"file":     {want: true},
		"link":     {},
		"shared":   {},
		"replaced": {change: replace},
	} {
		if testCase.change == nil {
			testCase.change = func() {}
		}

		got, err := fsutil.IsOnlyEntry(dir, name, testCase.change)
		require.NoError(t, err, name)
		assert.Equal(t, testCase.want, got, name)
	}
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

func TestWriteFileKeepsALink(t *testing.T) {
	t.Parallel()

	if runtime.GOOS == "windows" {
		t.Skip("links need extra rights there")
	}

	dir := t.TempDir()
	file, link := filepath.Join(dir, "file"), filepath.Join(dir, "link")
	require.NoError(t, os.Symlink("file", link))

	require.NoError(t, fsutil.WriteFile(link, []byte("x"), 0o600))

	info, err := os.Lstat(link)
	require.NoError(t, err)
	assert.Equal(t, os.ModeSymlink, info.Mode().Type(), "the link is still a link")

	data, err := os.ReadFile(file) //nolint:gosec // a file of this test
	require.NoError(t, err)
	assert.Equal(t, "x", string(data))

	require.Error(t, fsutil.WriteFile(dir, nil, 0o600), "a folder is no file")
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
		assertOwnedBy(t, uid, path)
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

// TestWriteFileAsRoot needs root, like TestFilesWrittenAsRoot.
func TestWriteFileAsRoot(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}

	t.Setenv("SUDO_UID", "1000")

	home := t.TempDir()
	require.NoError(t, os.Chown(home, 1000, 1000))

	settings := filepath.Join(home, ".ksail", "settings.json")
	require.NoError(t, fsutil.WriteFile(settings, []byte("x"), 0o600))
	assertOwnedBy(t, 1000, filepath.Dir(settings))
	assertOwnedBy(t, 1000, settings)
}

func assertOwnedBy(t *testing.T, uid int, path string) {
	t.Helper()

	owner, found := fsutil.OwnerOf(path)
	require.True(t, found, path)
	assert.Equal(t, uid, owner.UID, path)
}

// TestLinkedFoldersAsRoot checks files and folders behind a link. It needs root, like
// TestFilesWrittenAsRoot.
func TestLinkedFoldersAsRoot(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}

	t.Setenv("SUDO_UID", "1000")

	home, system, data := t.TempDir(), t.TempDir(), t.TempDir()
	require.NoError(t, os.Chown(home, 1000, 1000))
	require.NoError(t, os.Chown(data, 1000, 1000))

	for target, want := range map[string]int{system: 0, data: 1000} {
		link := filepath.Join(home, "to-"+strconv.Itoa(want))
		require.NoError(t, os.Symlink(target, link))
		require.NoError(t, os.Lchown(link, 1000, 1000))

		created := filepath.Join(link, "new", "nested")
		require.NoError(t, fsutil.MkdirAll(created, 0o700))

		written := filepath.Join(link, "written")
		require.NoError(t, fsutil.AtomicWriteFile(written, nil, 0o600))

		byLibrary := filepath.Join(link, "library")
		require.NoError(t, fsutil.WithOwner(byLibrary, func() error {
			return os.WriteFile(byLibrary, nil, 0o600)
		}))

		for _, path := range []string{filepath.Dir(created), created, written, byLibrary} {
			owner, found := fsutil.OwnerOf(path)
			require.True(t, found, path)
			assert.Equal(t, want, owner.UID, path)
		}
	}
}

// TestGiveFolderAsRoot needs root, like TestFilesWrittenAsRoot.
func TestGiveFolderAsRoot(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}

	t.Setenv("SUDO_UID", "1000")

	home, system := t.TempDir(), t.TempDir()
	require.NoError(t, os.Chown(home, 1000, 1000))
	require.NoError(t, os.WriteFile(filepath.Join(home, ".profile"), nil, 0o600))

	// Made by a library, together with the folders around it.
	state := filepath.Join(home, ".local", "state")
	made := filepath.Join(state, "k9s")
	require.NoError(t, os.MkdirAll(filepath.Join(made, "clusters"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(made, "clusters", "log"), nil, 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(made, "theirs"), nil, 0o600))
	require.NoError(t, os.Chown(filepath.Join(made, "theirs"), 1001, 1001))

	fsutil.GiveFolder(made)

	for _, path := range []string{
		filepath.Join(home, ".local"), state, made,
		filepath.Join(made, "clusters"), filepath.Join(made, "clusters", "log"),
	} {
		assertOwnedBy(t, 1000, path)
	}

	assertOwnedBy(t, 1001, filepath.Join(made, "theirs"))

	// A folder of root that also holds something else stays as it is.
	kept := filepath.Join(home, "kept")
	require.NoError(t, os.MkdirAll(filepath.Join(kept, "k9s"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(kept, "secret"), nil, 0o600))
	fsutil.GiveFolder(filepath.Join(kept, "k9s"))
	assertOwnedBy(t, 0, kept)
	assertOwnedBy(t, 0, filepath.Join(kept, "k9s"))

	// So does a folder that holds only something else, because the library wrote in another place.
	unrelated := filepath.Join(home, "unrelated")
	require.NoError(t, os.MkdirAll(filepath.Join(unrelated, "other"), 0o700))
	fsutil.GiveFolder(filepath.Join(unrelated, "k9s"))
	assertOwnedBy(t, 0, unrelated)
	assertOwnedBy(t, 0, filepath.Join(unrelated, "other"))

	// So does everything outside the folders of the user.
	outside := filepath.Join(system, "state", "k9s")
	require.NoError(t, os.MkdirAll(outside, 0o700))
	fsutil.GiveFolder(outside)
	assertOwnedBy(t, 0, filepath.Dir(outside))
	assertOwnedBy(t, 0, outside)
}
