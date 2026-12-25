package fsutil

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
)

// sudoUIDEnv names the variable in which sudo passes on the ID of the user who ran it.
const sudoUIDEnv = "SUDO_UID"

// owner is the user and group that a file belongs to.
type owner struct {
	uid int
	gid int
}

// MkdirAll creates a directory and its missing parents. With sudo, those in a folder of the user
// who ran it belong to that user instead of root.
func MkdirAll(dir string, perm os.FileMode) error {
	var created []string

	for current := filepath.Clean(dir); ; current = filepath.Dir(current) {
		_, err := os.Lstat(current)
		if err == nil || filepath.Dir(current) == current {
			break
		}

		created = append(created, current)
	}

	err := os.MkdirAll(dir, perm)
	if err != nil {
		return fmt.Errorf("create directory: %w", err)
	}

	if !isRoot() {
		return nil
	}

	// The outermost folder comes first, because each one takes its owner from the folder it is in.
	for _, folder := range slices.Backward(created) {
		target, ok := newFileOwner(folder, os.Getenv(sudoUIDEnv), ownerOf)
		if ok {
			// The folder is usable by root either way, so a filesystem without owners is no error.
			_ = os.Lchown(folder, target.uid, target.gid)
		}
	}

	return nil
}

// keepOwner gives a file that is about to replace path the owner that path should have.
func keepOwner(replacement *os.File, path string) {
	if !isRoot() {
		return
	}

	target, ok := replacementOwner(path, os.Getenv(sudoUIDEnv), ownerOf)
	if ok {
		// The write itself works either way, so a filesystem without owners is no error.
		_ = replacement.Chown(target.uid, target.gid)
	}
}

// isRoot reports whether KSail may give files to another user. It is always false on Windows.
func isRoot() bool {
	return os.Geteuid() == 0
}

// replacementOwner returns the owner of the file at path, or the owner for a new file there.
func replacementOwner(
	path, sudoUID string,
	ownerOf func(path string) (owner, bool),
) (owner, bool) {
	current, ok := ownerOf(path)
	if ok {
		return current, true
	}

	return newFileOwner(path, sudoUID, ownerOf)
}

// newFileOwner returns the owner of the folder that path is in, if that is the user who ran sudo.
// Elsewhere a new file belongs to root, as without KSail.
func newFileOwner(
	path, sudoUID string,
	ownerOf func(path string) (owner, bool),
) (owner, bool) {
	folder, ok := ownerOf(filepath.Dir(path))
	if !ok || strconv.Itoa(folder.uid) != sudoUID {
		return owner{}, false
	}

	return folder, true
}
