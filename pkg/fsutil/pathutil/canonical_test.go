package pathutil_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/fsutil/pathutil"
)

// resolvedTempDir returns a symlink-free temporary directory, so expected paths compare
// equal on systems whose temporary directory is itself a symlink.
func resolvedTempDir(t *testing.T) string {
	t.Helper()

	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}

	return dir
}

func symlinkOrSkip(t *testing.T, target, link string) {
	t.Helper()

	err := os.Symlink(target, link)
	if err != nil {
		t.Skipf("symlinks not supported: %v", err)
	}
}

func assertCanonical(t *testing.T, path, want string) {
	t.Helper()

	got, err := pathutil.EvalCanonicalPath(path)
	if err != nil {
		t.Fatalf("EvalCanonicalPath(%q): %v", path, err)
	}

	if got != want {
		t.Fatalf("EvalCanonicalPath(%q) = %q; want %q", path, got, want)
	}
}

func TestEvalCanonicalPath_SymlinkToMissingTargetResolvesToTarget(t *testing.T) {
	t.Parallel()

	root := resolvedTempDir(t)
	outside := resolvedTempDir(t)
	link := filepath.Join(root, "link")
	target := filepath.Join(outside, "missing.txt")

	symlinkOrSkip(t, target, link)

	assertCanonical(t, link, target)
}

func TestEvalCanonicalPath_RelativeSymlinkChainToMissingTarget(t *testing.T) {
	t.Parallel()

	dir := resolvedTempDir(t)
	symlinkOrSkip(t, "second", filepath.Join(dir, "first"))
	missing := filepath.Join("..", filepath.Base(dir)+"-missing.txt")
	symlinkOrSkip(t, missing, filepath.Join(dir, "second"))

	assertCanonical(t, filepath.Join(dir, "first"), dir+"-missing.txt")
}

func TestEvalCanonicalPath_MissingFileKeepsParentFallback(t *testing.T) {
	t.Parallel()

	missing := filepath.Join(resolvedTempDir(t), "missing.txt")

	assertCanonical(t, missing, missing)
}

// dotDotAfterDirLink builds root/out/a, root/dirlink pointing at it, and returns the
// "dirlink/../missing" target string, uncleaned, together with root/out/missing, where the
// kernel lands a write through it.
func dotDotAfterDirLink(t *testing.T, root string) (string, string) {
	t.Helper()

	nested := filepath.Join(root, "out", "a")

	err := os.MkdirAll(nested, 0o750)
	if err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}

	symlinkOrSkip(t, nested, filepath.Join(root, "dirlink"))

	sep := string(filepath.Separator)

	return "dirlink" + sep + ".." + sep + "missing", filepath.Join(root, "out", "missing")
}

func TestEvalCanonicalPath_DotDotAfterSymlinkedDirectory(t *testing.T) {
	t.Parallel()

	root := resolvedTempDir(t)
	relative, want := dotDotAfterDirLink(t, root)
	sep := string(filepath.Separator)

	symlinkOrSkip(t, relative, filepath.Join(root, "relative-link"))
	symlinkOrSkip(t, root+sep+relative, filepath.Join(root, "absolute-link"))

	assertCanonical(t, filepath.Join(root, "relative-link"), want)
	assertCanonical(t, filepath.Join(root, "absolute-link"), want)
	assertCanonical(t, root+sep+relative, want)
}
