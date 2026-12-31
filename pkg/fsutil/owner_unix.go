//go:build unix

package fsutil

import (
	"os"
	"syscall"
)

// ownerFrom returns the owner in info. For a link it is the owner of the link itself.
func ownerFrom(info os.FileInfo) (owner, bool) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return owner{}, false
	}

	return owner{
		uid:     int(stat.Uid),
		gid:     int(stat.Gid),
		regular: info.Mode().IsRegular(),
		shared:  stat.Nlink > 1,
	}, true
}
