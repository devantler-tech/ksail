package kubeconform

import (
	"context"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strings"

	"github.com/yannh/kubeconform/pkg/resource"
	"github.com/yannh/kubeconform/pkg/validator"
)

// builtinSchemaLocation names kubeconform's own registry of Kubernetes schemas.
const builtinSchemaLocation = "default"

// customResourceValidator checks custom resources without asking the built-in
// Kubernetes registry first. That registry never has their schemas, and a network
// error on the pointless lookup would fail validation although the real schema is
// supplied or cached.
type customResourceValidator struct {
	validator.Validator

	custom validator.Validator
	// withoutCatalog checks types that the catalog is known not to have.
	withoutCatalog validator.Validator
	// missing is nil when a missing schema must be looked up every time.
	missing *missingSchemas
}

// createDefaultValidator combines the ordinary locations with a second engine
// that leaves out the built-in registry for custom resources.
func (c *Client) createDefaultValidator(
	opts *ValidationOptions,
	schemaLocations []string,
) (validator.Validator, error) {
	builtin, err := c.createValidatorWithLocations(opts, schemaLocations)
	if err != nil {
		return nil, err
	}

	// The implicit registry always comes first. A "default" the caller supplied
	// itself comes later and keeps its place.
	custom, err := c.createValidatorWithLocations(opts, schemaLocations[1:])
	if err != nil {
		return nil, fmt.Errorf("custom resources: %w", err)
	}

	combined := &customResourceValidator{Validator: builtin, custom: custom}

	// Without IgnoreMissingSchemas a missing schema is a failure, and a refresh
	// exists to ask again. Both need the catalog's current answer.
	if !opts.IgnoreMissingSchemas || opts.schemaRefresh != nil {
		return combined, nil
	}

	cacheDir := opts.cacheDirectory()
	last := len(schemaLocations) - 1

	// The engine restores its own registries for an empty list, so the catalog's
	// place is taken by a location that never has a schema.
	combined.withoutCatalog, err = c.createValidatorWithLocations(
		opts,
		append(slices.Clone(schemaLocations[1:last]), filepath.Join(cacheDir, noSchemaLocation)),
	)
	if err != nil {
		return nil, fmt.Errorf("custom resources without the catalog: %w", err)
	}

	combined.missing = &missingSchemas{
		directory: cacheDir,
		baseURL:   c.catalogBaseURL,
		skipKinds: opts.SkipKinds,
	}

	return combined, nil
}

// ValidateResource picks the engine from the resource's API group. Resources
// without a readable signature keep the ordinary engine's error reporting.
func (v *customResourceValidator) ValidateResource(res resource.Resource) validator.Result {
	// Signature caches its lenient result, and a cached one makes the engine skip
	// its own strict checks. Read it from a copy.
	probe := res

	sig, err := probe.Signature()
	if err == nil && sig != nil && IsCustomResourceVersion(sig.Version) {
		return v.validateCustomResource(res, sig)
	}

	return v.Validator.ValidateResource(res)
}

// ValidateWithContext validates every resource in the stream, expanding lists
// like the wrapped engine does.
func (v *customResourceValidator) ValidateWithContext(
	ctx context.Context,
	filename string,
	reader io.ReadCloser,
) []validator.Result {
	defer func() { _ = reader.Close() }()

	results := []validator.Result{}

	resources, _ := resource.FromStream(ctx, filename, reader)
	for res := range resources {
		results = append(results, v.ValidateResource(res))
	}

	return results
}

// Validate validates every resource in the stream.
func (v *customResourceValidator) Validate(
	filename string,
	reader io.ReadCloser,
) []validator.Result {
	return v.ValidateWithContext(context.Background(), filename, reader)
}

// validateCustomResource asks the catalog for a schema unless it recently had none.
// A failed request is an error and not a skipped resource, so it is never remembered.
func (v *customResourceValidator) validateCustomResource(
	res resource.Resource,
	sig *resource.Signature,
) validator.Result {
	if v.missing == nil {
		return v.custom.ValidateResource(res)
	}

	if v.missing.known(sig) {
		return v.withoutCatalog.ValidateResource(res)
	}

	result := v.custom.ValidateResource(res)
	if result.Status == validator.Skipped {
		v.missing.remember(sig)
	}

	return result
}

// IsCustomResourceVersion reports whether an apiVersion cannot belong to
// Kubernetes itself. Its own groups are either undotted ("apps") or end in
// ".k8s.io". Some custom resources use that suffix too; they keep the ordinary
// lookup, so a new Kubernetes group is never left unvalidated.
func IsCustomResourceVersion(apiVersion string) bool {
	group, _, found := strings.Cut(apiVersion, "/")

	return found && strings.Contains(group, ".") && !strings.HasSuffix(group, ".k8s.io")
}
