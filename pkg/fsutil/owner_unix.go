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

	return owner{uid: int(stat.Uid), gid: int(stat.Gid)}, true
}
