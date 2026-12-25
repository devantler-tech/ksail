package kubeconform

import (
	"context"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/yannh/kubeconform/pkg/resource"
	"github.com/yannh/kubeconform/pkg/validator"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/kubernetes/scheme"
)

// schemaKubernetesVersion is the Kubernetes version whose schemas are used.
const schemaKubernetesVersion = "master"

// kubernetesGroupSuffix ends the dotted groups of Kubernetes itself and of its extensions.
const kubernetesGroupSuffix = ".k8s.io"

// customResourceValidator checks custom resources without asking the built-in
// Kubernetes registry first. That registry never has their schemas, and a network
// error on the pointless lookup would fail validation although the real schema is
// supplied or cached.
type customResourceValidator struct {
	validator.Validator

	custom validator.Validator
	// extension checks types such as Gateway. It asks the built-in registry last.
	extension validator.Validator
	// suppliedOnly checks types that are known to have no schema in the other places.
	suppliedOnly validator.Validator
	// Both are nil when a missing schema must be looked up every time.
	missingCustom    *missingSchemas
	missingExtension *missingSchemas
}

// createDefaultValidator combines the ordinary locations with two more engines. One
// leaves out the built-in registry for custom resources, the other asks it last.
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

	extension, err := c.createValidatorWithLocations(
		opts,
		append(slices.Clone(schemaLocations[1:]), schemaLocations[0]),
	)
	if err != nil {
		return nil, fmt.Errorf("extensions of Kubernetes: %w", err)
	}

	combined := &customResourceValidator{
		Validator: builtin,
		custom:    custom,
		extension: extension,
	}

	// Without IgnoreMissingSchemas a missing schema is a failure, and a refresh
	// exists to ask again. Both need the current answers.
	if !opts.IgnoreMissingSchemas || opts.schemaRefresh != nil {
		return combined, nil
	}

	err = c.rememberMissingSchemas(combined, opts, schemaLocations)
	if err != nil {
		return nil, err
	}

	return combined, nil
}

// rememberMissingSchemas lets the validator skip lookups that recently found nothing.
func (c *Client) rememberMissingSchemas(
	combined *customResourceValidator,
	opts *ValidationOptions,
	schemaLocations []string,
) error {
	cacheDir := opts.cacheDirectory()
	last := len(schemaLocations) - 1

	// The engine restores its own registries for an empty list, so their place is
	// taken by a location that never has a schema.
	suppliedOnly, err := c.createValidatorWithLocations(
		opts,
		append(slices.Clone(schemaLocations[1:last]), filepath.Join(cacheDir, noSchemaLocation)),
	)
	if err != nil {
		return fmt.Errorf("resources without a schema: %w", err)
	}

	combined.suppliedOnly = suppliedOnly
	combined.missingCustom = &missingSchemas{
		directory: cacheDir,
		schemaURLs: func(sig *resource.Signature) []string {
			return []string{catalogSchemaURL(c.catalogBaseURL, sig)}
		},
		skipKinds: opts.SkipKinds,
	}
	combined.missingExtension = &missingSchemas{
		directory: cacheDir,
		schemaURLs: func(sig *resource.Signature) []string {
			return []string{
				catalogSchemaURL(c.catalogBaseURL, sig),
				registrySchemaURL(c.registryBaseURL, opts.Strict, sig),
			}
		},
		skipKinds: opts.SkipKinds,
	}

	return nil
}

// ValidateResource picks the engine from the resource's API group. Resources
// without a readable signature keep the ordinary engine's error reporting.
func (v *customResourceValidator) ValidateResource(res resource.Resource) validator.Result {
	// Signature caches its lenient result, and a cached one makes the engine skip
	// its own strict checks. Read it from a copy.
	probe := res

	sig, err := probe.Signature()

	switch {
	case err != nil || sig == nil:
		return v.Validator.ValidateResource(res)
	case IsCustomResourceVersion(sig.Version):
		return v.validateUnlessMissing(res, sig, v.custom, v.missingCustom)
	case IsKubernetesExtensionVersion(sig.Version):
		return v.validateUnlessMissing(res, sig, v.extension, v.missingExtension)
	default:
		return v.Validator.ValidateResource(res)
	}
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

// validateUnlessMissing uses the engine unless its sources recently had no schema.
// A failed request is an error and not a skipped resource, so it is never remembered.
func (v *customResourceValidator) validateUnlessMissing(
	res resource.Resource,
	sig *resource.Signature,
	engine validator.Validator,
	missing *missingSchemas,
) validator.Result {
	if missing == nil {
		return engine.ValidateResource(res)
	}

	if missing.known(sig) {
		return v.suppliedOnly.ValidateResource(res)
	}

	result := engine.ValidateResource(res)
	if result.Status == validator.Skipped {
		missing.remember(sig)
	}

	return result
}

// IsCustomResourceVersion reports whether an apiVersion cannot belong to
// Kubernetes itself. Its own groups are either undotted ("apps") or end in
// ".k8s.io". Some custom resources use that suffix too, see
// IsKubernetesExtensionVersion.
func IsCustomResourceVersion(apiVersion string) bool {
	group, _, found := strings.Cut(apiVersion, "/")

	return found && strings.Contains(group, ".") && !strings.HasSuffix(group, kubernetesGroupSuffix)
}

// IsKubernetesExtensionVersion reports whether an apiVersion ends in ".k8s.io" but is no
// group that this KSail version knows as Kubernetes' own. It is then most likely a custom
// resource such as Gateway or VolumeSnapshot, whose schema only the catalog has. It can
// also be a newer Kubernetes group, so the built-in registry is still asked.
func IsKubernetesExtensionVersion(apiVersion string) bool {
	group, _, found := strings.Cut(apiVersion, "/")

	return found && strings.HasSuffix(group, kubernetesGroupSuffix) &&
		!slices.Contains(kubernetesGroups(), group)
}

// kubernetesGroups returns the API groups that ship with Kubernetes. It fills a scheme of
// its own, because other packages can add their types to the shared one.
//
//nolint:gochecknoglobals // The list never changes and is needed for every resource.
var kubernetesGroups = sync.OnceValue(func() []string {
	builtin := runtime.NewScheme()
	utilruntime.Must(scheme.AddToScheme(builtin))

	versions := builtin.PrioritizedVersionsAllGroups()
	groups := make([]string, 0, len(versions)+1)

	// The registry has the aggregation API's schema, but client-go lacks its types.
	groups = append(groups, "apiregistration.k8s.io")

	for _, version := range versions {
		groups = append(groups, version.Group)
	}

	return groups
})
