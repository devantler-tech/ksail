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

	// registryBaseURL is the registry of Kubernetes' own schemas, the engine's "default".
	registryBaseURL = "https://raw.githubusercontent.com/yannh/kubernetes-json-schema/master/"
	// registryPathTemplate is where that registry keeps the schema of one type.
	registryPathTemplate = "{{.NormalizedKubernetesVersion}}-standalone{{.StrictSuffix}}/" +
		"{{.ResourceKind}}{{.KindSuffix}}.json"

	// missingSchemaLifetime is how long KSail trusts that no source has a schema
	// for a type. A schema added to a source is found at the latest after this time.
	missingSchemaLifetime = 24 * time.Hour
	// missingSchemaSuffix keeps these records apart from the schemas in the cache.
	missingSchemaSuffix = ".missing"
	// noSchemaLocation never has a schema. It is a fixed relative path, because the engine
	// reads a location as a URL and a template: a user's folder name could break either.
	noSchemaLocation = ".ksail-no-schema/{{.ResourceKind}}.json"
)

// missingSchemas remembers in the schema cache which types have no schema anywhere.
type missingSchemas struct {
	directory string
	// schemaURLs lists every address at which the engine asks for a type's schema, in
	// order. The record is named after the last one, so it stands for all of them.
	schemaURLs func(sig *resource.Signature) []string
	skipKinds  []string
}

// known reports whether every source recently had no schema for the type. A schema
// that reached the cache after the record was written is newer evidence.
func (m *missingSchemas) known(sig *resource.Signature) bool {
	if m.cached(sig) {
		return false
	}

	path, _ := m.record(sig)

	info, err := os.Stat(path)
	if err != nil {
		return false
	}

	age := time.Since(info.ModTime())

	return age >= 0 && age < missingSchemaLifetime
}

// remember records that no source has a schema for a type the engine skipped.
// The engine also skips excluded kinds, and types whose schema it downloaded but
// could not read. Neither says that the schema is missing. An unwritten record only
// means that the next run asks again.
func (m *missingSchemas) remember(sig *resource.Signature) {
	if slices.Contains(m.skipKinds, sig.Kind) ||
		slices.Contains(m.skipKinds, sig.GroupVersionKind()) {
		return
	}

	if m.cached(sig) {
		return
	}

	path, url := m.record(sig)
	_ = replaceCachedSchema(m.directory, filepath.Base(path), []byte(url+"\n"))
}

// cached reports whether the cache has, or may have, a schema from one of the sources.
func (m *missingSchemas) cached(sig *resource.Signature) bool {
	return slices.ContainsFunc(m.schemaURLs(sig), func(url string) bool {
		_, err := os.Stat(m.schemaPath(url))

		return !os.IsNotExist(err)
	})
}

// record is the file that says the type has no schema, and the address it names.
func (m *missingSchemas) record(sig *resource.Signature) (string, string) {
	urls := m.schemaURLs(sig)
	last := urls[len(urls)-1]

	return m.schemaPath(last) + missingSchemaSuffix, last
}

// schemaPath is the file in which the engine caches the schema from an address.
func (m *missingSchemas) schemaPath(url string) string {
	sum := sha256.Sum256([]byte(url))

	return filepath.Join(m.directory, hex.EncodeToString(sum[:]))
}

// catalogSchemaURL is the address that catalogPathTemplate gives for the type.
func catalogSchemaURL(baseURL string, sig *resource.Signature) string {
	group, version, _ := strings.Cut(sig.Version, "/")

	return baseURL + group + "/" + strings.ToLower(sig.Kind) + "_" + version + ".json"
}

// registrySchemaURL is the address that registryPathTemplate gives for a grouped type.
func registrySchemaURL(baseURL string, strict bool, sig *resource.Signature) string {
	folder := schemaKubernetesVersion + "-standalone"
	if strict {
		folder += "-strict"
	}

	group, version, _ := strings.Cut(sig.Version, "/")
	name, _, _ := strings.Cut(group, ".")

	return baseURL + folder + "/" + strings.ToLower(sig.Kind+"-"+name+"-"+version) + ".json"
}

// forgetMissingSchemas removes all records, so that the next run asks again.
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
