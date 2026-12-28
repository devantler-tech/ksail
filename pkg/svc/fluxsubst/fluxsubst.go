// Package fluxsubst implements a cobra-free engine that expands Flux postBuild
// variable references (${VAR}, ${VAR:-default}, ${VAR:=default}) in Kubernetes
// YAML using type-aware placeholders derived from cached JSON schemas.
//
// It is consumed by the workload validate command so that kustomize output
// containing un-substituted Flux variables still validates against kubeconform
// without a live cluster. Schema lookups are disk-cache only (no network) to
// keep validation fast, deterministic, and offline-friendly.
package fluxsubst

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/devantler-tech/ksail/v7/pkg/client/kubeconform"
	"github.com/yannh/kubeconform/pkg/cache"
	yamlv3 "gopkg.in/yaml.v3"
	yamlio "k8s.io/apimachinery/pkg/util/yaml"
	"sigs.k8s.io/yaml"
)

// fluxVarPattern matches Flux postBuild variable references:
// ${VAR}, ${VAR:-default}, and ${VAR:=default}.
// Groups: 1 = variable name, 2 = operator (:- or :=), 3 = default value.
var fluxVarPattern = regexp.MustCompile(`\$\{([a-zA-Z_][a-zA-Z0-9_]*)(?:(:-|:=)([^}]*))?\}`)

const (
	// kubeconformSchemaURLCount is the most URLs schemaURLs returns for one kind.
	kubeconformSchemaURLCount = 3

	placeholderString = "placeholder"

	typeString = "string"

	// substituteKey set to substituteDisabled, as a label or an annotation, opts
	// a resource out of Flux substitution.
	substituteKey      = "kustomize.toolkit.fluxcd.io/substitute"
	substituteDisabled = "disabled"
)

// schemaRegistry provides thread-safe caching of parsed JSON schemas keyed by "apiVersion/kind".
type schemaRegistry struct {
	cache     sync.Map
	options   *SchemaOptions
	variables *regexp.Regexp
}

// ExpandFluxSubstitutions expands Flux postBuild variable references in YAML
// data using type-aware placeholders derived from JSON schemas.
//
// For each YAML document:
//   - ${VAR:-default} / ${VAR:=default} → uses the default value
//   - ${VAR} as entire scalar value → looks up the expected JSON schema type
//     and substitutes a typed placeholder ("placeholder", 0, or true)
//   - ${VAR} mixed with other text → substitutes "placeholder" (string context)
//   - a resource labelled or annotated kustomize.toolkit.fluxcd.io/substitute:
//     disabled is left alone, as Flux leaves it
//
// Falls back to regex-based string placeholder expansion when YAML parsing fails.
func ExpandFluxSubstitutions(data []byte) []byte {
	return expandFluxSubstitutions(data, nil, fluxVarPattern)
}

// ExpandFluxSubstitutionsWithOptions uses validation's effective schema locations
// and strictness while retaining offline, cache-only remote schema lookup.
func ExpandFluxSubstitutionsWithOptions(data []byte, opts SchemaOptions) []byte {
	return expandFluxSubstitutions(data, &opts, fluxVarPattern)
}

// ExpandFluxPlaceholder expands only the named validation placeholder.
// Other sequences, including escaped Flux expressions, remain literal.
func ExpandFluxPlaceholder(data []byte, name string, opts *SchemaOptions) []byte {
	variable := regexp.MustCompile(`\$\{(` + regexp.QuoteMeta(name) + `)()()\}`)

	return expandFluxSubstitutions(data, opts, variable)
}

// expandFluxSubstitutions shares one parsed-schema registry only within this input stream.
func expandFluxSubstitutions(data []byte, opts *SchemaOptions, variables *regexp.Regexp) []byte {
	if !variables.Match(data) {
		return data
	}

	docs := splitYAMLDocuments(data)
	if len(docs) == 0 {
		return data
	}

	// Cache parsed schemas only within this invocation. Later validation runs must
	// observe refreshed files and schemas that were absent on an earlier run.
	schemas := &schemaRegistry{options: opts, variables: variables}

	expanded := make([][]byte, 0, len(docs))
	for _, doc := range docs {
		expanded = append(expanded, schemas.expandDocument(doc))
	}

	return bytes.Join(expanded, []byte("\n---\n"))
}

// splitYAMLDocuments splits multi-document YAML using a YAML-aware reader
// that correctly handles document separators ("---") regardless of position,
// trailing whitespace, or carriage returns.
//
// This is a round-trip-preserving splitter (documents are kept verbatim apart
// from outer trimming), distinct from fsutil.SplitYAMLDocuments which strips
// leading document markers for lossy read-only detection callers.
func splitYAMLDocuments(data []byte) [][]byte {
	// Round-trip-preserving YAML reader loop. Structurally similar to clusterapi's
	// splitManifests but with distinct error handling (fall back to the whole input
	// here vs. hard error there), so the two are deliberately kept separate.
	// jscpd:ignore-start
	reader := yamlio.NewYAMLReader(bufio.NewReader(bytes.NewReader(data)))

	var docs [][]byte

	for {
		doc, err := reader.Read()
		if errors.Is(err, io.EOF) {
			break
		}

		if err != nil {
			return [][]byte{data}
		}
		// jscpd:ignore-end

		doc = bytes.TrimSpace(doc)
		if len(doc) == 0 {
			continue
		}

		docs = append(docs, doc)
	}

	if len(docs) == 0 {
		return [][]byte{data}
	}

	return docs
}

// expandDocument expands variable references in a single YAML document.
func (reg *schemaRegistry) expandDocument(doc []byte) []byte {
	if !reg.variables.Match(doc) {
		return doc
	}

	var obj any

	err := yaml.Unmarshal(doc, &obj)
	if err != nil {
		return reg.expandFallback(doc)
	}

	switch typedObj := obj.(type) {
	case map[string]any:
		return reg.expandMapDocument(typedObj, doc)
	case []any:
		return reg.expandListDocument(typedObj, doc)
	default:
		return reg.expandFallback(doc)
	}
}

// expandMapDocument expands variable references in a YAML document with a map root.
func (reg *schemaRegistry) expandMapDocument(obj map[string]any, doc []byte) []byte {
	if _, isList := listItems(obj); !isList && substitutionDisabled(obj) {
		return doc
	}

	apiVersion, _ := obj["apiVersion"].(string)
	kind, _ := obj["kind"].(string)

	schema := reg.load(apiVersion, kind)
	if schema == nil && reg.options != nil {
		if _, deferred := reg.options.DeferredKinds[apiVersion+"/"+kind]; deferred {
			return doc
		}
	}

	reg.expandObject(obj, schema)

	out, err := yaml.Marshal(obj)
	if err != nil {
		return reg.expandFallback(doc)
	}

	return out
}

// expandObject expands obj in place. In a list, an item that opts out keeps its
// references: kustomize splits a list into its items before Flux reads each
// one's own metadata, so an opt-out on the list itself reaches none of them.
func (reg *schemaRegistry) expandObject(obj map[string]any, schema map[string]any) {
	items, isList := listItems(obj)
	if !isList {
		reg.walkAndExpand(obj, "", schema)

		return
	}

	original := slices.Clone(items)

	for idx, item := range items {
		if object, isMap := item.(map[string]any); isMap && substitutionDisabled(object) {
			items[idx] = nil
		}
	}

	reg.walkAndExpand(obj, "", schema)

	for idx := range items {
		if items[idx] == nil {
			items[idx] = original[idx]
		}
	}
}

// listItems returns obj's items when it is a list kustomize splits.
func listItems(obj map[string]any) ([]any, bool) {
	kind, _ := obj["kind"].(string)
	items, isSequence := obj["items"].([]any)

	return items, isSequence && strings.HasSuffix(kind, "List")
}

// substitutionDisabled reports whether obj opts out of Flux substitution, by the
// label or annotation kustomize-controller reads before it substitutes a resource.
func substitutionDisabled(obj map[string]any) bool {
	metadata, _ := obj["metadata"].(map[string]any)

	for _, field := range []string{"labels", "annotations"} {
		values, _ := metadata[field].(map[string]any)
		if values[substituteKey] == substituteDisabled {
			return true
		}
	}

	return false
}

// expandListDocument expands variable references in a YAML document with a list root
// (e.g., JSON6902 patch list). There is no single apiVersion/kind,
// so map elements are walked with a nil schema.
func (reg *schemaRegistry) expandListDocument(list []any, doc []byte) []byte {
	for idx, elem := range list {
		if mapElem, isMap := elem.(map[string]any); isMap {
			reg.walkAndExpand(mapElem, "", nil)
			list[idx] = mapElem
		}
	}

	out, err := yaml.Marshal(list)
	if err != nil {
		return reg.expandFallback(doc)
	}

	return out
}

// expandFallback performs simple regex-based expansion when YAML parsing fails.
// Variable references are expanded using defaults with fallback to placeholder values.
func (reg *schemaRegistry) expandFallback(data []byte) []byte {
	return reg.variables.ReplaceAllFunc(data, func(match []byte) []byte {
		groups := reg.variables.FindSubmatch(match)
		if len(groups) < 4 { //nolint:mnd // regex groups: full, name, op, default
			return match
		}

		return []byte(resolveInlineVar(string(groups[1]), string(groups[2]), string(groups[3])))
	})
}

// walkAndExpand recursively walks the parsed YAML structure and expands variable references.
func (reg *schemaRegistry) walkAndExpand(obj any, path string, schema map[string]any) any {
	switch val := obj.(type) {
	case map[string]any:
		for key, child := range val {
			val[key] = reg.walkAndExpand(child, path+"/"+key, schema)
		}

		return val
	case []any:
		for idx, item := range val {
			val[idx] = reg.walkAndExpand(item, fmt.Sprintf("%s/%d", path, idx), schema)
		}

		return val
	case string:
		return reg.expandStringValue(val, path, schema)
	default:
		return obj
	}
}

// expandStringValue expands Flux variable references in a string value.
func (reg *schemaRegistry) expandStringValue(val, path string, schema map[string]any) any {
	if !reg.variables.MatchString(val) {
		return val
	}

	// Check if the entire value is a single substitution (bare or with default)
	match := reg.variables.FindStringSubmatch(val)
	if match != nil && match[0] == val {
		return expandSingleVar(match, path, schema)
	}

	// Mixed text — expand inline (always string context)
	return reg.expandMixedText(val)
}

// expandSingleVar expands a value that consists entirely of a single variable reference.
func expandSingleVar(match []string, path string, schema map[string]any) any {
	operator := match[2]
	defaultVal := match[3]
	schemaType := getSchemaTypeAtPath(schema, path)

	if operator == "" {
		return typedPlaceholderValue(schemaType)
	}

	return parseTypedDefault(defaultVal, schemaType)
}

// expandMixedText expands variable references embedded within other text (always string context).
func (reg *schemaRegistry) expandMixedText(val string) string {
	return reg.variables.ReplaceAllStringFunc(val, func(match string) string {
		groups := reg.variables.FindStringSubmatch(match)
		if len(groups) < 4 { //nolint:mnd // regex groups: full, name, op, default
			return match
		}

		return resolveInlineVar(groups[1], groups[2], groups[3])
	})
}

// resolveInlineVar resolves a single variable reference in a mixed-text context to a string.
func resolveInlineVar(_, operator, defaultVal string) string {
	switch operator {
	case "":
		return placeholderString
	case ":=", ":-":
		return defaultVal
	default:
		return placeholderString
	}
}

// typedPlaceholderValue returns a Go value matching the schema type.
// When marshaled by sigs.k8s.io/yaml, these produce correctly typed YAML scalars.
func typedPlaceholderValue(schemaType string) any {
	switch schemaType {
	case "integer":
		return 0
	case "number":
		return 0.0
	case "boolean":
		return true
	default:
		return placeholderString
	}
}

// parseTypedDefault parses a default value string into the appropriate Go type
// based on the schema type, so that sigs.k8s.io/yaml marshals it without quotes.
// When the schema type is unknown (empty string), YAML-native type inference is
// used, matching Flux's behavior where substitution occurs at the text level.
func parseTypedDefault(defaultVal, schemaType string) any {
	trimmed := strings.TrimSpace(defaultVal)

	switch schemaType {
	case "integer":
		return parseInteger(trimmed, defaultVal)
	case "number":
		return parseNumber(trimmed, defaultVal)
	case "boolean":
		return parseBoolean(trimmed, defaultVal)
	case typeString:
		return defaultVal
	default:
		return inferYAMLType(trimmed, defaultVal)
	}
}

// yamlScalar returns the value YAML reads trimmed as: what the field holds once Flux has
// substituted the text and the manifest is parsed. It returns nil when trimmed is not
// valid YAML.
func yamlScalar(trimmed string) any {
	var value any

	err := yamlv3.Unmarshal([]byte(trimmed), &value)
	if err != nil {
		return nil
	}

	return value
}

// parseInteger returns the default as an int64 when YAML reads the whole value as an integer
// (decimal, 0x hexadecimal or 0o octal). Anything else, such as "3oops" or "3.14", stays the
// string Flux substitutes, so an integer field still fails validation on it.
func parseInteger(trimmed, defaultVal string) any {
	if value, ok := yamlScalar(trimmed).(int); ok {
		return int64(value)
	}

	return defaultVal
}

// parseNumber returns the default as a float64 when YAML reads the whole value as a number,
// including .inf and .nan. Anything else stays the string Flux substitutes.
func parseNumber(trimmed, defaultVal string) any {
	switch value := yamlScalar(trimmed).(type) {
	case int:
		return float64(value)
	case uint64:
		return float64(value)
	case float64:
		return value
	default:
		return defaultVal
	}
}

func parseBoolean(trimmed, defaultVal string) any {
	if trimmed == "true" {
		return true
	}

	if trimmed == "false" {
		return false
	}

	return defaultVal
}

// inferYAMLType uses YAML-native type inference so that values like "2" become
// integers and "true" becomes a boolean, matching how YAML would parse the
// substituted text.
func inferYAMLType(trimmed, defaultVal string) any {
	var typedVal any

	err := yaml.Unmarshal([]byte(trimmed), &typedVal)
	if err == nil && typedVal != nil {
		return typedVal
	}

	return defaultVal
}

// load returns the JSON schema for a Kubernetes resource from disk cache, or nil if unavailable.
// Network fetching is intentionally omitted to keep validation fast, deterministic, and
// offline-friendly. Schemas are available if kubeconform has previously cached them on disk.
func (reg *schemaRegistry) load(apiVersion, kind string) map[string]any {
	if apiVersion == "" || kind == "" {
		return nil
	}

	cacheKey := apiVersion + "/" + kind

	if cached, ok := reg.cache.Load(cacheKey); ok {
		schema, _ := cached.(map[string]any)

		return schema
	}

	var schema map[string]any
	if reg.options == nil {
		schema = fetchSchemaFromDisk(apiVersion, kind)
	} else {
		schema = fetchSchemaWithOptions(apiVersion, kind, *reg.options)
	}

	reg.cache.Store(cacheKey, schema)

	return schema
}

// fetchSchemaFromDisk tries to load a schema from kubeconform's disk cache. The cache is
// read through kubeconform's own cache package, so the lookup uses exactly the file name
// kubeconform stores a downloaded schema under.
func fetchSchemaFromDisk(apiVersion, kind string) map[string]any {
	diskCache := cache.NewOnDiskCache(schemaCacheDir())

	for _, schemaURL := range schemaURLs(apiVersion, kind) {
		if schema := readCachedSchema(diskCache, schemaURL); schema != nil {
			return schema
		}
	}

	return nil
}

// schemaCacheDir returns the schema cache directory.
func schemaCacheDir() string {
	return kubeconform.DefaultSchemaCacheDir()
}

// schemaURLs returns the URLs kubeconform downloads (and caches) a schema for the given
// apiVersion/kind from, in lookup order: the built-in Kubernetes schemas, in kubeconform's
// default and strict variants, then the datree CRDs catalog for a grouped API.
// The catalog comes first for extensions such as gateway.networking.k8s.io.
//
// The built-in URL mirrors kubeconform's "default" schema location at Kubernetes version
// "master": its kind suffix uses only the first label of the API group, so
// networking.k8s.io/v1 Ingress is ingress-networking-v1.json.
func schemaURLs(apiVersion, kind string) []string {
	kindLower := strings.ToLower(kind)
	group, version := splitAPIVersion(apiVersion)

	kindSuffix := "-" + strings.ToLower(version)

	if group != "" {
		firstLabel, _, _ := strings.Cut(group, ".")
		kindSuffix = "-" + strings.ToLower(firstLabel) + kindSuffix
	}

	urls := make([]string, 0, kubeconformSchemaURLCount)

	for _, variant := range []string{"master-standalone", "master-standalone-strict"} {
		urls = append(urls, fmt.Sprintf(
			"https://raw.githubusercontent.com/yannh/kubernetes-json-schema/master/%s/%s%s.json",
			variant, kindLower, kindSuffix,
		))
	}

	if group != "" {
		catalogURL := fmt.Sprintf(
			"https://raw.githubusercontent.com/datreeio/CRDs-catalog/main/%s/%s_%s.json",
			group, kindLower, version,
		)

		if kubeconform.IsKubernetesExtensionVersion(apiVersion) {
			return append([]string{catalogURL}, urls...)
		}

		urls = append(urls, catalogURL)
	}

	return urls
}

// splitAPIVersion splits "apps/v1" into ("apps", "v1") or "v1" into ("", "v1").
func splitAPIVersion(apiVersion string) (string, string) {
	parts := strings.SplitN(apiVersion, "/", 2) //nolint:mnd // splitting group/version
	if len(parts) == 2 {                        //nolint:mnd // group/version pair
		return parts[0], parts[1]
	}

	return "", parts[0]
}

// parseJSONSchema parses raw JSON bytes into a schema map.
func parseJSONSchema(data []byte) map[string]any {
	var schema map[string]any

	err := json.Unmarshal(data, &schema)
	if err != nil {
		return nil
	}

	return schema
}

// getSchemaTypeAtPath walks a JSON schema following a path like "/spec/replicas"
// and returns the type of the field ("string", "integer", "number", "boolean").
// Returns empty string when the schema is nil, path is empty, or type cannot be resolved.
func getSchemaTypeAtPath(schema map[string]any, path string) string {
	if schema == nil || path == "" {
		return ""
	}

	trimmed := strings.TrimPrefix(path, "/")
	segments := strings.Split(trimmed, "/")
	current := schema

	for _, seg := range segments {
		current = resolveSchemaNode(current, seg)
		if current == nil {
			return ""
		}
	}

	return schemaNodeType(current)
}

// resolveSchemaNode navigates one level deeper into a JSON schema for a given key.
func resolveSchemaNode(schema map[string]any, key string) map[string]any {
	if result := resolveFromProperties(schema, key); result != nil {
		return result
	}

	if result := resolveFromItems(schema, key); result != nil {
		return result
	}

	return resolveFromCombiners(schema, key)
}

func resolveFromProperties(schema map[string]any, key string) map[string]any {
	props, found := schema["properties"].(map[string]any)
	if !found {
		return nil
	}

	child, childFound := props[key].(map[string]any)
	if !childFound {
		return nil
	}

	return child
}

func resolveFromItems(schema map[string]any, key string) map[string]any {
	items, ok := schema["items"].(map[string]any)
	if !ok {
		return nil
	}

	if isNumericIndex(key) {
		return items
	}

	return nil
}

func resolveFromCombiners(schema map[string]any, key string) map[string]any {
	for _, combinerKey := range []string{"allOf", "anyOf", "oneOf"} {
		arr, ok := schema[combinerKey].([]any)
		if !ok {
			continue
		}

		for _, entry := range arr {
			sub, ok := entry.(map[string]any)
			if !ok {
				continue
			}

			if result := resolveSchemaNode(sub, key); result != nil {
				return result
			}
		}
	}

	return nil
}

// schemaNodeType extracts the type from a JSON schema node.
func schemaNodeType(schema map[string]any) string {
	if typeVal, ok := schema["type"].(string); ok {
		return typeVal
	}

	if arr, ok := schema["type"].([]any); ok {
		for _, item := range arr {
			if typeVal, ok := item.(string); ok && typeVal != "null" {
				return typeVal
			}
		}
	}

	return ""
}

// isNumericIndex checks if a string represents a numeric array index.
func isNumericIndex(str string) bool {
	if len(str) == 0 {
		return false
	}

	for _, char := range str {
		if char < '0' || char > '9' {
			return false
		}
	}

	return true
}
