//go:build unix

package fsutil

import (
	"os"
	"syscall"
)

func ownerOf(path string) (owner, bool) {
	info, err := os.Lstat(path)
	if err != nil {
		return owner{}, false
	}

	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return owner{}, false
	}

	return owner{uid: int(stat.Uid), gid: int(stat.Gid), regular: info.Mode().IsRegular()}, true
}

// giveTo changes the owner of a folder or a plain file. It leaves links alone, because they can lead
// to a file elsewhere on the system. Files work either way, so there is no error to report.
func giveTo(path string, target owner) {
	file, err := os.OpenFile( //nolint:gosec // G304: the owner of the folder is checked by the caller
		path,
		os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK,
		0,
	)
	if err != nil {
		return
	}

	defer func() { _ = file.Close() }()

	info, err := file.Stat()
	if err != nil {
		return
	}

	stat, ok := info.Sys().(*syscall.Stat_t)
	if ok && (info.IsDir() || info.Mode().IsRegular() && stat.Nlink == 1) {
		_ = file.Chown(target.uid, target.gid)
	}
}
