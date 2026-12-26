package fsutil

import (
	"fmt"
	"os"
	"path/filepath"
)

// AtomicWriteFileWithRename exposes AtomicWriteFile with an injected rename so
// black-box tests can simulate a rename failure on any platform.
func AtomicWriteFileWithRename(
	path string,
	data []byte,
	perm os.FileMode,
	rename func(oldpath, newpath string) error,
) error {
	return atomicWriteFile(path, data, perm, rename)
}

// FileOwner is the owner of a file or folder in tests.
type FileOwner struct {
	UID    int
	GID    int
	IsFile bool
}

// ReplacementOwner exposes the choice of owner for a file that KSail writes as root. The owners map
// stands in for the filesystem.
func ReplacementOwner(path, sudoUID string, owners map[string]FileOwner) (FileOwner, bool) {
	chosen, found := replacementOwner(path, sudoUID, func(path string) (owner, bool) {
		entry, exists := owners[path]

		return owner{uid: entry.UID, gid: entry.GID, regular: entry.IsFile}, exists
	})

	return FileOwner{UID: chosen.uid, GID: chosen.gid}, found
}

// OwnerOf exposes the owner read from the filesystem.
func OwnerOf(path string) (FileOwner, bool) {
	info, err := os.Lstat(path)
	if err != nil {
		return FileOwner{}, false
	}

	found, exists := ownerFrom(info)

	return FileOwner{UID: found.uid, GID: found.gid, IsFile: found.regular}, exists
}

// NewFileOwner exposes the owner that a new file at path gets, read from the filesystem.
func NewFileOwner(path, sudoUID string) (FileOwner, bool) {
	folder, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return FileOwner{}, false
	}

	defer func() { _ = folder.Close() }()

	chosen, found := newFileOwner(path, sudoUID, ownersIn(folder, path))

	return FileOwner{UID: chosen.uid, GID: chosen.gid}, found
}

// IsOnlyEntry opens the file or folder called name in dir, runs change, and exposes the check that
// comes before its owner is set.
func IsOnlyEntry(dir, name string, change func()) (bool, error) {
	folder, err := os.OpenRoot(dir)
	if err != nil {
		return false, fmt.Errorf("open folder: %w", err)
	}

	defer func() { _ = folder.Close() }()

	file, err := folder.Open(name)
	if err != nil {
		return false, fmt.Errorf("open entry: %w", err)
	}

	defer func() { _ = file.Close() }()

	change()

	return isOnlyEntry(folder, file), nil
}
