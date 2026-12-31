package fsutil

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"syscall"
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
	// shared is true for a file that also has another name, perhaps elsewhere on the system.
	shared bool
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
		giveToUser(folder)
	}

	return nil
}

// WriteFile writes data to path like os.WriteFile. With sudo, the file gets the same owner as if KSail
// had written it with AtomicWriteFile. Use it for a file that may be a link, which has to stay one.
func WriteFile(path string, data []byte, perm os.FileMode) error {
	return WithOwner(path, func() error {
		err := os.WriteFile(path, data, perm)
		if err != nil {
			return fmt.Errorf("write file: %w", err)
		}

		return nil
	})
}

// WithOwner runs write, which lets another program or library write the file at path. With sudo, the
// file and its folder then get the same owner as if KSail had written them, also when write fails.
func WithOwner(path string, write func() error) error {
	if !isRoot() {
		return write()
	}

	// If this fails, write runs into the same problem and reports it.
	_ = MkdirAll(filepath.Dir(path), ownerFolderMode)

	defer func() {
		canonical, err := EvalCanonicalPath(path)
		if err == nil {
			giveToUser(canonical)
		}
	}()

	return write()
}

// GiveFolder is for a folder that a library made, with everything in it. With sudo, all of it that
// belongs to root goes to the user who ran sudo, if the folder is in one of theirs. So do the folders
// around it that hold nothing else, because the library made those as well.
func GiveFolder(path string) {
	if !isRoot() {
		return
	}

	var around []string

	for current := filepath.Clean(path); ; current = filepath.Dir(current) {
		parent := filepath.Dir(current)
		if parent == current || !holdsOnly(parent, filepath.Base(current)) {
			break
		}

		around = append(around, parent)
	}

	// The outermost folder comes first, because each one takes its owner from the folder it is in.
	for _, folder := range slices.Backward(around) {
		giveFromRoot(folder)
	}

	_ = filepath.WalkDir(path, func(entry string, _ os.DirEntry, _ error) error {
		giveFromRoot(entry)

		return nil
	})
}

// holdsOnly reports whether the folder at path has exactly one entry, with this name. It reads two at
// most, because a folder around the one that a library made can hold thousands.
func holdsOnly(path, name string) bool {
	folder, err := os.OpenRoot(path)
	if err != nil {
		return false
	}

	defer func() { _ = folder.Close() }()

	list, err := folder.Open(".")
	if err != nil {
		return false
	}

	defer func() { _ = list.Close() }()

	// Enough to tell one entry from more. With only one there, the read ends early without an error.
	const enough = 2

	names, err := list.Readdirnames(enough)

	return err == nil && len(names) == 1 && names[0] == name
}

// giveFromRoot gives the folder or plain file at path to the user who ran sudo, unless it already
// belongs to someone other than root.
func giveFromRoot(path string) {
	info, err := os.Lstat(path)
	if err != nil {
		return
	}

	current, known := ownerFrom(info)
	if known && current.uid == 0 {
		giveToUser(path)
	}
}

// keepOwner gives a file that is about to replace path the owner that path should have.
func keepOwner(replacement *os.File, path string) {
	if !isRoot() {
		return
	}

	folder, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return
	}

	defer func() { _ = folder.Close() }()

	target, ok := replacementOwner(path, os.Getenv(sudoUIDEnv), ownersIn(folder, path))
	if ok && isOnlyEntry(folder, replacement) {
		// The write itself works either way, so a filesystem without owners is no error.
		_ = replacement.Chown(target.uid, target.gid)
	}
}

// giveToUser gives the folder or plain file at path to the user who ran sudo, if it should be theirs.
// Links and files with another name stay as they are, because they can lead elsewhere on the system.
// Files work either way, so there is no error to report.
//
// The folder that path is in is opened once, and everything else happens in it. So the owner always
// comes from the folder that is really used, also behind a link.
func giveToUser(path string) {
	folder, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return
	}

	defer func() { _ = folder.Close() }()

	target, chosen := replacementOwner(path, os.Getenv(sudoUIDEnv), ownersIn(folder, path))
	if !chosen {
		return
	}

	// Without O_NONBLOCK, opening a named pipe would wait for a writer.
	file, err := folder.OpenFile(filepath.Base(path), os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return
	}

	defer func() { _ = file.Close() }()

	if isOnlyEntry(folder, file) {
		_ = file.Chown(target.uid, target.gid)
	}
}

// ownersIn returns a function that gives the owner of path, or of the opened folder it is in.
func ownersIn(folder *os.Root, path string) func(string) (owner, bool) {
	return func(asked string) (owner, bool) {
		read, name := folder.Lstat, filepath.Base(path)
		if asked != path {
			read, name = folder.Stat, "."
		}

		info, err := read(name)
		if err != nil {
			return owner{}, false
		}

		return ownerFrom(info)
	}
}

// isOnlyEntry reports whether file is a folder or plain file in folder itself, and has no other name.
//
// The name and the number of names come from one lookup in the folder. Read one after the other, they
// could describe different moments.
func isOnlyEntry(folder *os.Root, file *os.File) bool {
	opened, err := file.Stat()
	if err != nil {
		return false
	}

	entry, err := folder.Lstat(filepath.Base(file.Name()))
	if err != nil || !os.SameFile(opened, entry) {
		return false
	}

	found, ok := ownerFrom(entry)

	return ok && (entry.IsDir() || found.regular && !found.shared)
}

// isRoot reports whether KSail may give files to another user. It is always false on Windows.
func isRoot() bool {
	return os.Geteuid() == 0
}

// replacementOwner returns the owner that the file at path should have after KSail wrote it with sudo.
//
// Only the user who ran sudo gets it. Anyone can place a file beforehand in a shared folder such as
// /tmp, and would otherwise get to read the credentials that KSail writes to it.
func replacementOwner(
	path, sudoUID string,
	ownerOf func(path string) (owner, bool),
) (owner, bool) {
	current, exists := ownerOf(path)
	if exists && current.regular && strconv.Itoa(current.uid) == sudoUID {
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
