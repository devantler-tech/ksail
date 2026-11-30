package pathutil_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/fsutil/pathutil"
)

func TestEvalCanonicalPath_SymlinkToMissingTarget(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	link := filepath.Join(dir, "link")

	err := os.Symlink(filepath.Join(t.TempDir(), "missing.txt"), link)
	if err != nil {
		t.Skipf("symlinks not supported: %v", err)
	}

	got, err := pathutil.EvalCanonicalPath(link)
	if !errors.Is(err, pathutil.ErrUnresolvedSymlink) {
		t.Fatalf("EvalCanonicalPath(%q) = %q, %v; want ErrUnresolvedSymlink", link, got, err)
	}
}

func TestEvalCanonicalPath_MissingFileKeepsParentFallback(t *testing.T) {
	t.Parallel()

	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}

	missing := filepath.Join(dir, "missing.txt")

	got, err := pathutil.EvalCanonicalPath(missing)
	if err != nil {
		t.Fatalf("EvalCanonicalPath(%q): %v", missing, err)
	}

	if got != missing {
		t.Fatalf("EvalCanonicalPath(%q) = %q; want %q", missing, got, missing)
	}
}
