package fsutil

import "os"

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
	found, exists := ownerOf(path)

	return FileOwner{UID: found.uid, GID: found.gid, IsFile: found.regular}, exists
}
