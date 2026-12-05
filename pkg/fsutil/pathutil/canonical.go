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
//
// A ".." is applied after the symlinks before it are resolved, as the kernel does, so the
// path is never cleaned lexically before resolution.
func EvalCanonicalPath(path string) (string, error) {
	abs, err := absUncleaned(path)
	if err != nil {
		return "", fmt.Errorf("resolving absolute path: %w", err)
	}

	return evalCanonicalPath(abs, 0)
}

// absUncleaned makes path absolute without cleaning it: filepath.Abs would drop a
// "dir/.." lexically even when dir is a symlink.
func absUncleaned(path string) (string, error) {
	if filepath.IsAbs(path) {
		return path, nil
	}

	if filepath.VolumeName(path) != "" || (path != "" && os.IsPathSeparator(path[0])) {
		// Windows drive- or root-relative path: rare, and only filepath.Abs can complete it.
		abs, err := filepath.Abs(path)
		if err != nil {
			return "", fmt.Errorf("making path absolute: %w", err)
		}

		return abs, nil
	}

	wd, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("getting working directory: %w", err)
	}

	return wd + string(filepath.Separator) + path, nil
}

// evalCanonicalPath canonicalizes abs, an absolute path that may still hold symlinks
// and "..".
func evalCanonicalPath(abs string, hops int) (string, error) {
	resolved, err := filepath.EvalSymlinks(abs)
	if err == nil {
		return resolved, nil
	}

	if !os.IsNotExist(err) {
		return "", fmt.Errorf("resolving symlinks: %w", err)
	}

	dir, base := splitUncleaned(abs)

	switch base {
	case "":
		return filepath.Clean(abs), nil
	case ".":
		return evalCanonicalPath(dir, hops)
	case "..":
		parent, parentErr := evalCanonicalPath(dir, hops)
		if parentErr != nil {
			return "", parentErr
		}

		return filepath.Dir(parent), nil
	}

	resolvedDir, dirErr := filepath.EvalSymlinks(dir)
	if dirErr != nil {
		return "", fmt.Errorf("resolving symlinks for parent: %w", dirErr)
	}

	return evalFinalComponent(resolvedDir, base, hops)
}

// evalFinalComponent canonicalizes base, a missing final component, inside resolvedDir.
// The component is inspected through an os.Root on resolvedDir, so these reads cannot
// leave the directory that EvalSymlinks already resolved.
func evalFinalComponent(resolvedDir, base string, hops int) (string, error) {
	joined := filepath.Join(resolvedDir, base)

	root, err := os.OpenRoot(resolvedDir)
	if err != nil {
		return "", fmt.Errorf("opening parent %s: %w", resolvedDir, err)
	}

	defer func() { _ = root.Close() }()

	info, lstatErr := root.Lstat(base)
	if lstatErr != nil || info.Mode()&fs.ModeSymlink == 0 {
		return joined, nil
	}

	if hops >= maxDanglingLinkHops {
		return "", fmt.Errorf("resolving symlinks for %s: %w", joined, errTooManyLinks)
	}

	target, err := root.Readlink(base)
	if err != nil {
		return "", fmt.Errorf("reading symlink %s: %w", joined, err)
	}

	if !filepath.IsAbs(target) {
		// Concatenate rather than filepath.Join, which would clean a ".." in the target
		// before the symlinks it follows are resolved.
		target = resolvedDir + string(filepath.Separator) + target
	}

	return evalCanonicalPath(target, hops+1)
}

// splitUncleaned splits abs into its parent and final component without cleaning either,
// ignoring trailing separators. A root has an empty final component.
func splitUncleaned(abs string) (string, string) {
	volume := filepath.VolumeName(abs)
	trimmed := abs

	for len(trimmed) > len(volume)+1 && os.IsPathSeparator(trimmed[len(trimmed)-1]) {
		trimmed = trimmed[:len(trimmed)-1]
	}

	dir, base := filepath.Split(trimmed)
	if dir == "" {
		dir = trimmed
	}

	return dir, base
}
