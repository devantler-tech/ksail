// Package schemacache lets tests validate manifests without the internet. It fills
// KSail's schema cache, in a throwaway home, with schemas stored in this repository.
package schemacache

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/devantler-tech/ksail/v7/internal/testutil/homeenv"
	"github.com/devantler-tech/ksail/v7/pkg/client/kubeconform"
)

const (
	// unreachableProxy refuses every connection, so a download fails at once instead
	// of succeeding on most runs. Go never uses a proxy for loopback test servers.
	unreachableProxy = "http://127.0.0.1:1"

	// sourceFieldCount is the number of columns in testdata/sources.txt.
	sourceFieldCount = 4

	// preparedEnv tells a test binary that a test started again as a child process that its
	// environment is ready. Such a test names its own proxy, which must stay.
	preparedEnv = "KSAIL_TEST_SCHEMA_CACHE"

	// missingSuffix marks a schema that the catalog does not have.
	missingSuffix = ".missing"

	cacheDirPerm  = 0o700
	cacheFilePerm = 0o600
)

// ErrInvalidSources is returned when testdata/sources.txt cannot be read as a table.
var ErrInvalidSources = errors.New("invalid schema sources")

// absent lists types that tests use and the CRDs catalog has no schema for. The cache
// records them as missing, so the catalog is not asked.
//
//nolint:gochecknoglobals // A constant list for the tests.
var absent = []string{
	"https://raw.githubusercontent.com/datreeio/CRDs-catalog/main/example.com/widget_v1.json",
	"https://raw.githubusercontent.com/datreeio/CRDs-catalog/main/example.com/widgetthing_v1.json",
	"https://raw.githubusercontent.com/datreeio/CRDs-catalog/main/ksail.io/cluster_v1alpha1.json",
}

//go:embed testdata/*.gz testdata/sources.txt
var stored embed.FS

// Source is one stored schema and where it came from.
type Source struct {
	// File is the compressed copy in testdata.
	File string
	// URL is the address from which kubeconform requests the schema.
	URL string
	// Commit is the upstream commit that holds exactly this version.
	Commit string
	// Blob is the Git object ID of the uncompressed schema in that commit.
	Blob string
}

// Sources lists the stored schemas.
func Sources() ([]Source, error) {
	table, err := stored.ReadFile("testdata/sources.txt")
	if err != nil {
		return nil, fmt.Errorf("read schema sources: %w", err)
	}

	var sources []Source

	for line := range strings.Lines(string(table)) {
		fields := strings.Fields(line)
		if len(fields) != sourceFieldCount {
			return nil, fmt.Errorf("%w: %q", ErrInvalidSources, line)
		}

		sources = append(
			sources,
			Source{File: fields[0], URL: fields[1], Commit: fields[2], Blob: fields[3]},
		)
	}

	return sources, nil
}

// Read returns the schema exactly as upstream published it.
func (s Source) Read() ([]byte, error) {
	compressed, err := stored.ReadFile("testdata/" + s.File)
	if err != nil {
		return nil, fmt.Errorf("read stored schema: %w", err)
	}

	reader, err := gzip.NewReader(bytes.NewReader(compressed))
	if err != nil {
		return nil, fmt.Errorf("open stored schema %s: %w", s.File, err)
	}

	defer func() { _ = reader.Close() }()

	schema, err := io.ReadAll(reader)
	if err != nil {
		return nil, fmt.Errorf("decompress stored schema %s: %w", s.File, err)
	}

	return schema, nil
}

// Fill writes the stored schemas, and a record of each absent one, to directory under the
// names KSail's schema cache uses.
func Fill(directory string) error {
	sources, err := Sources()
	if err != nil {
		return err
	}

	err = os.MkdirAll(directory, cacheDirPerm)
	if err != nil {
		return fmt.Errorf("create schema cache: %w", err)
	}

	for _, source := range sources {
		schema, err := source.Read()
		if err != nil {
			return err
		}

		err = os.WriteFile(cachePath(directory, source.URL), schema, cacheFilePerm)
		if err != nil {
			return fmt.Errorf("cache schema %s: %w", source.File, err)
		}
	}

	for _, url := range absent {
		err = os.WriteFile(cachePath(directory, url)+missingSuffix, []byte(url+"\n"), cacheFilePerm)
		if err != nil {
			return fmt.Errorf("record absent schema %s: %w", url, err)
		}
	}

	return nil
}

// cachePath is where the schema cache keeps the answer for a URL.
func cachePath(directory, url string) string {
	key := sha256.Sum256([]byte(url))

	return filepath.Join(directory, hex.EncodeToString(key[:]))
}

// RunFunc runs a test suite in a throwaway home whose schema cache is already filled,
// and refuses its downloads. A schema that is not stored here therefore fails its test
// on every run. Use it from TestMain in place of homeenv.RunFunc.
func RunFunc(run func() int) int {
	return homeenv.RunFunc(func() int {
		home, err := os.UserHomeDir()
		if err != nil {
			panic(fmt.Sprintf("schemacache: find the throwaway home: %v", err))
		}

		// The user's cache directory follows these two before the home directory.
		cache := filepath.Join(home, "cache")

		values := map[string]string{"XDG_CACHE_HOME": cache, "LocalAppData": cache}
		if os.Getenv(preparedEnv) == "" {
			values[preparedEnv] = "1"
			values["HTTP_PROXY"] = unreachableProxy
			values["HTTPS_PROXY"] = unreachableProxy
			values["NO_PROXY"] = ""
			values["no_proxy"] = ""
		}

		for key, value := range values {
			restore := setenv(key, value)
			defer restore()
		}

		err = Fill(kubeconform.DefaultSchemaCacheDir())
		if err != nil {
			panic(fmt.Sprintf("schemacache: %v", err))
		}

		return run()
	})
}

// setenv sets a variable and returns a function that restores the previous value.
func setenv(key, value string) func() {
	previous, had := os.LookupEnv(key)

	err := os.Setenv(key, value)
	if err != nil {
		panic(fmt.Sprintf("schemacache: set %s: %v", key, err))
	}

	return func() {
		if had {
			_ = os.Setenv(key, previous)
		} else {
			_ = os.Unsetenv(key)
		}
	}
}
