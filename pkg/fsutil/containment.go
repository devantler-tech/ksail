package fsutil

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// Path-containment operations.

// IsPathWithinDirectory reports whether path resolves to a location within
// allowedRoot, or is exactly allowedRoot. It checks the original spelling and
// its lexically cleaned form because callers can open either. A missing final
// file is allowed once its actual parent is verified. Empty inputs and any
// paths that cannot be resolved return false.
//
// This is the single home for the symlink-escape guard: callers that need a
// boolean containment check (chat sandboxing, cluster-directory writes) must
// use this rather than re-deriving the filepath.Rel / HasPrefix logic, so the
// guard cannot drift between call sites.
func IsPathWithinDirectory(path, allowedRoot string) bool {
	if path == "" || allowedRoot == "" {
		return false
	}

	canonRoot, verified := resolveContainmentPath(allowedRoot)
	if !verified {
		return false
	}

	canonPath, verified := resolveContainmentPath(path)
	if !verified || !canonicalPathWithin(canonRoot, canonPath) {
		return false
	}

	cleaned := filepath.Clean(path)
	if cleaned == path {
		return true
	}

	canonCleaned, verified := resolveContainmentPath(cleaned)

	return verified && canonicalPathWithin(canonRoot, canonCleaned)
}

// resolveContainmentPath follows a final symlink even when its destination does
// not yet exist. The general resolver keeps the final entry in that case so
// callers such as the atomic kubeconfig writer can replace the entry.
func resolveContainmentPath(path string) (string, bool) {
	if !filepath.IsAbs(path) {
		current, err := os.Getwd()
		if err != nil {
			return "", false
		}

		path = absoluteContainmentPath(current, path)
	}

	const maxSymlinks = 255

	for range maxSymlinks {
		if path == "" {
			return "", false
		}

		resolved, err := filepath.EvalSymlinks(path)
		if err == nil {
			return resolved, true
		}

		if !errors.Is(err, fs.ErrNotExist) {
			return "", false
		}

		destination, follow, ok := resolveMissingContainmentPath(path)
		if !ok || !follow {
			return destination, ok
		}

		path = destination
	}

	return "", false
}

func resolveMissingContainmentPath(path string) (string, bool, bool) {
	parent, leaf := filepath.Split(path)
	if leaf == "" {
		return "", false, false
	}

	parent, err := filepath.EvalSymlinks(parent)
	if err != nil {
		return "", false, false
	}

	entry := filepath.Join(parent, leaf)

	info, err := os.Lstat(entry)
	if errors.Is(err, fs.ErrNotExist) {
		return entry, false, true
	}

	if err != nil || info.Mode()&os.ModeSymlink == 0 {
		return "", false, false
	}

	target, err := os.Readlink(entry)
	if err != nil {
		return "", false, false
	}

	destination := absoluteContainmentPath(parent, target)

	return destination, true, destination != ""
}

// Avoid filepath.Abs and Join here because they would resolve ".." components
// lexically before EvalSymlinks sees the preceding symlink.
func absoluteContainmentPath(parent, path string) string {
	switch {
	case path == "":
		return ""
	case filepath.IsAbs(path):
		return path
	case filepath.VolumeName(path) != "":
		// A drive-relative path depends on the working directory of that drive.
		return ""
	case os.IsPathSeparator(path[0]):
		return filepath.VolumeName(parent) + path
	default:
		return parent + string(filepath.Separator) + path
	}
}

// canonicalPathWithin reports whether the already-canonical canonPath is equal
// to or nested under the already-canonical canonRoot. filepath.Rel is used
// rather than a raw string prefix so that a sibling such as "/base_evil/x"
// is not mistaken for a child of "/base".
func canonicalPathWithin(canonRoot, canonPath string) bool {
	if canonPath == canonRoot {
		return true
	}

	rel, err := filepath.Rel(canonRoot, canonPath)
	if err != nil {
		return false
	}

	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return false
	}

	return true
}
