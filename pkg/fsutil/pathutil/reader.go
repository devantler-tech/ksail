package pathutil

import (
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
)

var (
	// ErrInvalidRelativePath is returned when a file path does not descend from the base directory.
	ErrInvalidRelativePath = errors.New(
		"file path must be relative to and below the base directory",
	)

	// ErrNotRegularFile is returned when a path does not name a regular file
	// through ordinary directories.
	ErrNotRegularFile = errors.New("path does not name a regular file")

	// ErrFileTooLarge is returned when a file exceeds the specified read limit.
	ErrFileTooLarge = errors.New("file exceeds read limit")

	// ErrInvalidReadLimit is returned when a read limit is negative.
	ErrInvalidReadLimit = errors.New("read limit cannot be negative")
)

// OpenRegularFileWithin opens a regular file at relPath within basePath. It
// cleans the relative path and checks the base entry and descendant path for
// symlinks before opening the file through an [os.Root]. The caller closes the file.
func OpenRegularFileWithin(basePath, relPath string) (*os.File, error) {
	rel := filepath.Clean(relPath)
	if !filepath.IsLocal(relPath) || rel == "." {
		return nil, ErrInvalidRelativePath
	}

	base, err := os.Lstat(basePath)
	if err != nil {
		return nil, fmt.Errorf("inspect base directory %q: %w", basePath, err)
	}

	if !base.IsDir() {
		return nil, fmt.Errorf(
			"base %q is not an ordinary directory: %w",
			basePath,
			ErrNotRegularFile,
		)
	}

	root, err := os.OpenRoot(basePath)
	if err != nil {
		return nil, fmt.Errorf("open base directory %q: %w", basePath, err)
	}

	file, openErr := openRegularFile(root, rel)

	err = errors.Join(openErr, root.Close())
	if err != nil {
		if file != nil {
			err = errors.Join(err, file.Close())
		}

		return nil, err
	}

	return file, nil
}

func openRegularFile(root *os.Root, name string) (*os.File, error) {
	err := checkRegularFilePath(root, name)
	if err != nil {
		return nil, err
	}

	file, err := root.Open(name)
	if err != nil {
		return nil, fmt.Errorf("open file %q: %w", name, err)
	}

	info, statErr := file.Stat()
	if statErr == nil && !info.Mode().IsRegular() {
		statErr = ErrNotRegularFile
	}

	if statErr != nil {
		return nil, fmt.Errorf(
			"inspect opened file %q: %w",
			name,
			errors.Join(statErr, file.Close()),
		)
	}

	return file, nil
}

func checkRegularFilePath(root *os.Root, name string) error {
	parent := "."
	for part := range strings.SplitSeq(filepath.Dir(name), string(filepath.Separator)) {
		parent = filepath.Join(parent, part)

		info, err := root.Lstat(parent)
		if err != nil {
			return fmt.Errorf("inspect parent directory %q: %w", parent, err)
		}

		if !info.IsDir() {
			return fmt.Errorf(
				"parent %q is not an ordinary directory: %w",
				parent,
				ErrNotRegularFile,
			)
		}
	}

	info, err := root.Lstat(name)
	if err != nil {
		return fmt.Errorf("inspect file %q: %w", name, err)
	}

	if !info.Mode().IsRegular() {
		return fmt.Errorf("inspect file %q: %w", name, ErrNotRegularFile)
	}

	return nil
}

// ReadRegularFileWithin reads a regular file through [OpenRegularFileWithin].
// It returns ErrFileTooLarge if the file exceeds maxBytes and permits empty files.
func ReadRegularFileWithin(basePath, relPath string, maxBytes int64) ([]byte, error) {
	if maxBytes < 0 {
		return nil, ErrInvalidReadLimit
	}

	file, err := OpenRegularFileWithin(basePath, relPath)
	if err != nil {
		return nil, err
	}

	// Read one extra byte to distinguish an exact fit from a truncated read.
	readLimit := maxBytes
	if readLimit < math.MaxInt64 {
		readLimit++
	}

	data, readErr := io.ReadAll(io.LimitReader(file, readLimit))

	err = errors.Join(readErr, file.Close())
	if err != nil {
		return nil, fmt.Errorf("read file %q: %w", relPath, err)
	}

	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("read file %q: %w (%d bytes)", relPath, ErrFileTooLarge, maxBytes)
	}

	return data, nil
}
