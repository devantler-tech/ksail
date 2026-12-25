package kubeconform

import (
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

// createDefaultValidator orders the locations by the kind of type. The built-in Kubernetes
// registry never has the schemas of custom resources, so it is not asked for them. It is asked
// last for types such as Gateway, which only look like Kubernetes' own.
func (c *Client) createDefaultValidator(
	opts *ValidationOptions,
	schemaLocations []string,
) (validator.Validator, error) {
	combined, err := c.newSourceValidator(opts)
	if err != nil {
		return nil, err
	}

	builtin, err := c.newSources(opts, schemaLocations)
	if err != nil {
		return nil, err
	}

	// The implicit registry always comes first. A "default" the caller supplied
	// itself comes later and keeps its place.
	custom := builtin[1:]
	extension := append(slices.Clone(custom), builtin[0])

	combined.sources = func(sig *resource.Signature) []*schemaSource {
		switch {
		case IsCustomResourceVersion(sig.Version):
			return custom
		case IsKubernetesExtensionVersion(sig.Version):
			return extension
		default:
			return builtin
		}
	}

	// Without IgnoreMissingSchemas a missing schema is a failure, and a refresh
	// exists to ask again. Both need the current answers.
	if opts.IgnoreMissingSchemas && opts.schemaRefresh == nil {
		combined.known = builtin[1 : len(builtin)-1]
		combined.missing = c.rememberMissingSchemas(opts)
	}

	return combined, nil
}

// newSources prepares schema locations.
func (c *Client) newSources(opts *ValidationOptions, locations []string) ([]*schemaSource, error) {
	sources := make([]*schemaSource, 0, len(locations))

	for _, location := range locations {
		source, err := c.newSource(opts, location)
		if err != nil {
			return nil, err
		}

		sources = append(sources, source)
	}

	return sources, nil
}

// rememberMissingSchemas lets the validator skip lookups that recently found nothing.
// Kubernetes' own types have a schema, so they are never remembered.
func (c *Client) rememberMissingSchemas(
	opts *ValidationOptions,
) func(sig *resource.Signature) *missingSchemas {
	custom := &missingSchemas{
		directory: opts.cacheDirectory(),
		schemaURLs: func(sig *resource.Signature) []string {
			return []string{catalogSchemaURL(c.catalogBaseURL, sig)}
		},
	}
	extension := &missingSchemas{
		directory: opts.cacheDirectory(),
		schemaURLs: func(sig *resource.Signature) []string {
			return []string{
				catalogSchemaURL(c.catalogBaseURL, sig),
				registrySchemaURL(c.registryBaseURL, opts.Strict, sig),
			}
		},
	}

	return func(sig *resource.Signature) *missingSchemas {
		switch {
		case IsCustomResourceVersion(sig.Version):
			return custom
		case IsKubernetesExtensionVersion(sig.Version):
			return extension
		default:
			return nil
		}
	}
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
