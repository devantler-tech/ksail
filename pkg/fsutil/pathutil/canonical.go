// Package pathutil provides filesystem path canonicalization without tool dependencies.
package pathutil

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// maxDanglingLinkHops bounds how many dangling symlinks EvalCanonicalPath follows in a row,
// so a link chain rewritten while it is being resolved cannot recurse forever.
const maxDanglingLinkHops = 255

// errTooManyLinks reports a chain of dangling symlinks longer than maxDanglingLinkHops.
var errTooManyLinks = errors.New("too many links")

// EvalCanonicalPath returns the absolute, symlink-resolved form of a path.
// If the path does not exist, it resolves its parent and appends the final component.
// If the final component is a symlink whose target does not exist, it returns the
// canonical form of that target, where a write through the symlink would land.
func EvalCanonicalPath(path string) (string, error) {
	return evalCanonicalPath(path, 0)
}

func evalCanonicalPath(path string, hops int) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("resolving absolute path: %w", err)
	}

	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		if !os.IsNotExist(err) {
			return "", fmt.Errorf("resolving symlinks: %w", err)
		}

		dir := filepath.Dir(abs)
		base := filepath.Base(abs)

		resolvedDir, dirErr := filepath.EvalSymlinks(dir)
		if dirErr != nil {
			return "", fmt.Errorf("resolving symlinks for parent: %w", dirErr)
		}

		info, lstatErr := os.Lstat(abs)
		if lstatErr == nil && info.Mode()&fs.ModeSymlink != 0 {
			return evalDanglingLink(abs, resolvedDir, hops)
		}

		return filepath.Join(resolvedDir, base), nil
	}

	return resolved, nil
}

// evalDanglingLink canonicalizes the target of link, a symlink whose target does not
// exist, inside the already-resolved directory that holds it.
func evalDanglingLink(link, resolvedDir string, hops int) (string, error) {
	if hops >= maxDanglingLinkHops {
		return "", fmt.Errorf("resolving symlinks for %s: %w", link, errTooManyLinks)
	}

	target, err := os.Readlink(link)
	if err != nil {
		return "", fmt.Errorf("reading symlink %s: %w", link, err)
	}

	if !filepath.IsAbs(target) {
		target = filepath.Join(resolvedDir, target)
	}

	return evalCanonicalPath(target, hops+1)
}
