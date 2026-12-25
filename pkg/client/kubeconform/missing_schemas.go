package kubeconform

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/yannh/kubeconform/pkg/resource"
)

const (
	// catalogBaseURL is the CRDs catalog, which has schemas for many custom resources.
	catalogBaseURL = "https://raw.githubusercontent.com/datreeio/CRDs-catalog/main/"
	// catalogPathTemplate is where a catalog keeps the schema of one type.
	catalogPathTemplate = "{{.Group}}/{{.ResourceKind}}_{{.ResourceAPIVersion}}.json"

	// missingSchemaLifetime is how long KSail trusts that the catalog has no schema
	// for a type. A schema added to the catalog is found at the latest after this time.
	missingSchemaLifetime = 24 * time.Hour
	// missingSchemaSuffix keeps these records apart from the schemas in the cache.
	missingSchemaSuffix = ".missing"
	// noSchemaLocation never has a schema. It is a fixed relative path, because the engine
	// reads a location as a URL and a template: a user's folder name could break either.
	noSchemaLocation = ".ksail-no-schema/{{.ResourceKind}}.json"
)

// missingSchemas remembers in the schema cache which types the catalog does not have.
type missingSchemas struct {
	directory string
	baseURL   string
	skipKinds []string
}

// known reports whether the catalog recently had no schema for the type. A schema
// that reached the cache after the record was written is newer evidence.
func (m *missingSchemas) known(sig *resource.Signature) bool {
	path := m.schemaPath(sig)

	_, err := os.Stat(path)
	if !os.IsNotExist(err) {
		return false
	}

	info, err := os.Stat(path + missingSchemaSuffix)
	if err != nil {
		return false
	}

	age := time.Since(info.ModTime())

	return age >= 0 && age < missingSchemaLifetime
}

// remember records that the catalog has no schema for a type the engine skipped.
// The engine also skips excluded kinds, and types whose schema it downloaded but
// could not read. Neither says that the schema is missing. An unwritten record only
// means that the next run asks the catalog again.
func (m *missingSchemas) remember(sig *resource.Signature) {
	if slices.Contains(m.skipKinds, sig.Kind) ||
		slices.Contains(m.skipKinds, sig.GroupVersionKind()) {
		return
	}

	path := m.schemaPath(sig)

	_, err := os.Stat(path)
	if !os.IsNotExist(err) {
		return
	}

	_ = replaceCachedSchema(
		m.directory,
		filepath.Base(path)+missingSchemaSuffix,
		[]byte(m.schemaURL(sig)+"\n"),
	)
}

// schemaURL is the address the engine asks for the type's schema.
func (m *missingSchemas) schemaURL(sig *resource.Signature) string {
	group, version, _ := strings.Cut(sig.Version, "/")

	return m.baseURL + group + "/" + strings.ToLower(sig.Kind) + "_" + version + ".json"
}

// schemaPath is the file in which the engine caches the type's schema.
func (m *missingSchemas) schemaPath(sig *resource.Signature) string {
	sum := sha256.Sum256([]byte(m.schemaURL(sig)))

	return filepath.Join(m.directory, hex.EncodeToString(sum[:]))
}

// forgetMissingSchemas removes all records, so that the next run asks the catalog again.
func forgetMissingSchemas(directory string) error {
	entries, err := os.ReadDir(directory)
	if os.IsNotExist(err) {
		return nil
	}

	if err != nil {
		return fmt.Errorf("list missing schemas: %w", err)
	}

	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), missingSchemaSuffix) {
			continue
		}

		err = os.Remove(filepath.Join(directory, entry.Name()))
		if err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("forget missing schema: %w", err)
		}
	}

	return nil
}
