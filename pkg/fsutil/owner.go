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

// ownerFolderMode lets only the owner into a folder that is created for a file with an owner.
const ownerFolderMode = 0o700

// owner is the user and group that a file or folder belongs to.
type owner struct {
	uid int
	gid int
	// regular is false for folders, links and everything else that is not a plain file.
	regular bool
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
			giveTo(folder, target)
		}
	}

	return nil
}

// WithOwner runs write, which lets another program or library write the file at path. As root, the
// file and its folder then get the same owner as if KSail had written them, also when write fails.
func WithOwner(path string, write func() error) error {
	if !isRoot() {
		return write()
	}

	// If this fails, write runs into the same problem and reports it.
	_ = MkdirAll(filepath.Dir(path), ownerFolderMode)

	defer func() {
		canonical, err := EvalCanonicalPath(path)
		if err != nil {
			return
		}

		target, ok := replacementOwner(canonical, os.Getenv(sudoUIDEnv), ownerOf)
		if ok {
			giveTo(canonical, target)
		}
	}()

	return write()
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

// replacementOwner returns the owner that the file at path should have after KSail wrote it.
//
// A file keeps its owner only if that is the user who ran sudo or the owner of the folder. In a
// shared folder such as /tmp, anyone can place a file beforehand, and would otherwise get to read the
// credentials that KSail writes to it. Every other file is treated as a new one.
func replacementOwner(
	path, sudoUID string,
	ownerOf func(path string) (owner, bool),
) (owner, bool) {
	current, exists := ownerOf(path)
	if exists && current.regular {
		folder, ok := ownerOf(filepath.Dir(path))
		if strconv.Itoa(current.uid) == sudoUID || ok && current.uid == folder.uid {
			return current, true
		}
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
