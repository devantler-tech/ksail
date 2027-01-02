package pathutil_test

import (
	"errors"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/fsutil/pathutil"
)

func TestReadRegularFileWithinLimit(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name, contents string
		limit          int64
		wantErr        error
	}{
		{name: "below limit", contents: "abc", limit: 4},
		{name: "exact limit", contents: "abc", limit: 3},
		{name: "above limit", contents: "abc", limit: 2, wantErr: pathutil.ErrFileTooLarge},
		{name: "empty file", limit: 0},
		{name: "zero limit", contents: "a", limit: 0, wantErr: pathutil.ErrFileTooLarge},
		{name: "negative limit", limit: -1, wantErr: pathutil.ErrInvalidReadLimit},
		{name: "maximum limit", contents: "abc", limit: math.MaxInt64},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			base := t.TempDir()
			name := filepath.Join("nested", "file.txt")
			writeFixture(t, filepath.Join(base, name), test.contents)

			data, err := pathutil.ReadRegularFileWithin(base, name, test.limit)
			if !errors.Is(err, test.wantErr) {
				t.Fatalf("ReadRegularFileWithin returned error %v, want %v", err, test.wantErr)
			}

			if err != nil {
				if data != nil {
					t.Fatalf("ReadRegularFileWithin returned data with error %v", err)
				}

				return
			}

			if string(data) != test.contents {
				t.Fatalf("ReadRegularFileWithin returned %q, want %q", data, test.contents)
			}
		})
	}
}

func TestOpenRegularFileWithinRequiresOrdinaryPath(t *testing.T) {
	t.Parallel()

	const nestedFile = "nested/file.txt"
	for _, test := range []struct {
		name, base, path, link, target string
		wantErr                        error
	}{
		{name: "missing file", base: "base", path: "missing", wantErr: os.ErrNotExist},
		{name: "directory", base: "base", path: "nested", wantErr: pathutil.ErrNotRegularFile},
		{
			name: "outside path", base: "base", path: "../file.txt",
			wantErr: pathutil.ErrInvalidRelativePath,
		},
		{
			name: "linked base", base: "linked", path: nestedFile, link: "linked", target: "base",
			wantErr: pathutil.ErrNotRegularFile,
		},
		{
			name: "linked file", base: "base", path: "link.txt",
			link: "base/link.txt", target: "base/" + nestedFile, wantErr: pathutil.ErrNotRegularFile,
		},
		{
			name: "linked parent", base: "base", path: "linked/file.txt",
			link: "base/linked", target: "base/nested", wantErr: pathutil.ErrNotRegularFile,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			writeFixture(t, filepath.Join(dir, "base", nestedFile), "fixture")

			if test.link != "" {
				symlinkFixture(t, filepath.Join(dir, test.target), filepath.Join(dir, test.link))
			}

			file, err := pathutil.OpenRegularFileWithin(filepath.Join(dir, test.base), test.path)
			if file != nil {
				closeErr := file.Close()
				if closeErr != nil {
					t.Errorf("close file: %v", closeErr)
				}

				t.Error("OpenRegularFileWithin returned a file")
			}

			if !errors.Is(err, test.wantErr) {
				t.Fatalf("OpenRegularFileWithin returned error %v, want %v", err, test.wantErr)
			}
		})
	}
}

func writeFixture(t *testing.T, path, content string) {
	t.Helper()

	err := os.MkdirAll(filepath.Dir(path), 0o700)
	if err != nil {
		t.Fatal(err)
	}

	err = os.WriteFile(path, []byte(content), 0o600)
	if err != nil {
		t.Fatal(err)
	}
}

func symlinkFixture(t *testing.T, target, link string) {
	t.Helper()

	const errPrivilegeNotHeld syscall.Errno = 1314

	err := os.Symlink(target, link)
	if err != nil && runtime.GOOS == "windows" &&
		(errors.Is(err, errPrivilegeNotHeld) || errors.Is(err, os.ErrPermission)) {
		t.Skipf("symlink creation is not permitted: %v", err)
	}

	if err != nil {
		t.Fatal(err)
	}
}
