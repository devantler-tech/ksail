//go:build !unix

package fsutil

func ownerOf(string) (owner, bool) {
	return owner{}, false
}

func giveTo(string, owner) {}
