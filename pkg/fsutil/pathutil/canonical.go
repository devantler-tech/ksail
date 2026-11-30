// Package pathutil provides filesystem path canonicalization without tool dependencies.
package pathutil

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// ErrUnresolvedSymlink reports a path whose final component is a symlink to a missing target.
var ErrUnresolvedSymlink = errors.New("symlink target does not exist")

// EvalCanonicalPath returns the absolute, symlink-resolved form of a path.
// If the path does not exist, it resolves its parent and appends the final component.
// A final component that is a symlink to a missing target is an error, not a missing path:
// its own name says nothing about where a write through it would land.
func EvalCanonicalPath(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("resolving absolute path: %w", err)
	}

	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		if !os.IsNotExist(err) {
			return "", fmt.Errorf("resolving symlinks: %w", err)
		}

		_, lstatErr := os.Lstat(abs)
		if lstatErr == nil {
			return "", fmt.Errorf("resolving symlinks for %s: %w", abs, ErrUnresolvedSymlink)
		}

		dir := filepath.Dir(abs)
		base := filepath.Base(abs)

		resolvedDir, dirErr := filepath.EvalSymlinks(dir)
		if dirErr != nil {
			return "", fmt.Errorf("resolving symlinks for parent: %w", dirErr)
		}

		return filepath.Join(resolvedDir, base), nil
	}

	return resolved, nil
}
