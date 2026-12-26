//go:build !unix

package fsutil

import "os"

func ownerFrom(os.FileInfo) (owner, bool) {
	return owner{}, false
}
