package kubeconform

import (
	"context"
	"fmt"
	"io"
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

	custom, err := c.createValidatorWithLocations(
		opts,
		slices.DeleteFunc(slices.Clone(schemaLocations), func(location string) bool {
			return location == builtinSchemaLocation
		}),
	)
	if err != nil {
		return nil, fmt.Errorf("custom resources: %w", err)
	}

	return &customResourceValidator{Validator: builtin, custom: custom}, nil
}

// ValidateResource picks the engine from the resource's API group. Resources
// without a readable signature keep the ordinary engine's error reporting.
func (v *customResourceValidator) ValidateResource(res resource.Resource) validator.Result {
	// Signature caches its lenient result, and a cached one makes the engine skip
	// its own strict checks. Read it from a copy.
	probe := res

	sig, err := probe.Signature()
	if err == nil && sig != nil && IsCustomResourceVersion(sig.Version) {
		return v.custom.ValidateResource(res)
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

// IsCustomResourceVersion reports whether an apiVersion cannot belong to
// Kubernetes itself. Its own groups are either undotted ("apps") or end in
// ".k8s.io". Some custom resources use that suffix too; they keep the ordinary
// lookup, so a new Kubernetes group is never left unvalidated.
func IsCustomResourceVersion(apiVersion string) bool {
	group, _, found := strings.Cut(apiVersion, "/")

	return found && strings.Contains(group, ".") && !strings.HasSuffix(group, ".k8s.io")
}
