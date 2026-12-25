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

// ReplacementOwner exposes the choice of owner for a file that KSail writes as root. The owners map
// stands in for the filesystem and holds a user and group ID per path.
func ReplacementOwner(path, sudoUID string, owners map[string][2]int) ([2]int, bool) {
	chosen, found := replacementOwner(path, sudoUID, func(path string) (owner, bool) {
		ids, exists := owners[path]

		return owner{uid: ids[0], gid: ids[1]}, exists
	})

	return [2]int{chosen.uid, chosen.gid}, found
}

// OwnerOf exposes the owner read from the filesystem.
func OwnerOf(path string) ([2]int, bool) {
	found, ok := ownerOf(path)

	return [2]int{found.uid, found.gid}, ok
}
