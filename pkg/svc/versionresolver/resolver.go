package versionresolver

import (
	"context"
	"fmt"
	"slices"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote"
)

// Resolver discovers available versions from a container image registry.
type Resolver interface {
	// ListVersions returns all parseable version tags for the given image reference.
	// The imageRef should be a repository reference without a tag (e.g., "kindest/node").
	ListVersions(ctx context.Context, imageRef string) ([]Version, error)
}

// OCIResolver lists tags from OCI-compliant registries using the Distribution API.
type OCIResolver struct {
	// remoteOptions are passed to all remote calls (auth, transport, etc.)
	remoteOptions []remote.Option
}

// NewOCIResolver creates a new OCIResolver with optional remote options.
func NewOCIResolver(opts ...remote.Option) *OCIResolver {
	return &OCIResolver{remoteOptions: opts}
}

// ListVersions queries the OCI registry for all tags of the given repository
// and parses them into Version structs. Unparseable tags are silently skipped.
func (r *OCIResolver) ListVersions(ctx context.Context, imageRef string) ([]Version, error) {
	repo, err := name.NewRepository(imageRef)
	if err != nil {
		return nil, fmt.Errorf("%w: parsing repository %q: %w", ErrRegistryAccess, imageRef, err)
	}

	opts := append([]remote.Option{remote.WithContext(ctx)}, r.remoteOptions...)

	tags, err := remote.List(repo, opts...)
	if err != nil {
		return nil, fmt.Errorf("%w: listing tags for %q: %w", ErrRegistryAccess, imageRef, err)
	}

	return ParseTags(tags), nil
}

// UpgradeStep represents a single step in an upgrade path.
type UpgradeStep struct {
	Version  Version
	ImageRef string
}

// ComputeUpgradePath discovers available versions from the registry, filters to
// stable versions newer than currentTag, and returns an ordered upgrade path with the newest
// patch of each minor version: patch releases can be skipped, minor versions cannot.
// The suffix parameter filters versions by distribution-specific suffix (e.g., "k3s1").
// Pass empty string to match only tags without a suffix.
// With supported filters, the path ends at the newest version that all of them accept.
func ComputeUpgradePath(
	ctx context.Context,
	resolver Resolver,
	imageRef string,
	currentTag string,
	suffix string,
	supported ...func(Version) bool,
) ([]UpgradeStep, error) {
	current, err := ParseVersion(currentTag)
	if err != nil {
		return nil, fmt.Errorf("parsing current version: %w", err)
	}

	allVersions, err := resolver.ListVersions(ctx, imageRef)
	if err != nil {
		return nil, fmt.Errorf("listing versions for %s: %w", imageRef, err)
	}

	stable := FilterStable(allVersions)
	if len(stable) == 0 {
		return nil, fmt.Errorf("%w: repository %s", ErrNoVersionsFound, imageRef)
	}

	// If a suffix is specified (e.g., K3s tags like "v1.35.3-k3s1"),
	// filter to matching suffix before computing upgrade path.
	if suffix != "" {
		stable = MatchingSuffix(stable, suffix)
		if len(stable) == 0 {
			return nil, fmt.Errorf("%w: no versions with suffix %q in %s",
				ErrNoVersionsFound, suffix, imageRef)
		}
	} else {
		// When no suffix, only include tags without any suffix
		stable = MatchingSuffix(stable, "")
	}

	newer := NewerThan(stable, current)
	newer = keepSupported(newer, current, func(version Version) bool {
		return !slices.ContainsFunc(supported, func(accepts func(Version) bool) bool {
			return !accepts(version)
		})
	})

	if len(newer) == 0 {
		return nil, fmt.Errorf(
			"%w: already at latest supported version %s", ErrNoUpgradesAvailable, currentTag,
		)
	}

	return newestPatches(imageRef, newer), nil
}

// keepSupported drops the versions above the newest supported one. When the next minor version
// is supported and the running one no longer is, it also drops the running one's patches.
// Other unsupported versions stay: an upgrade cannot skip a minor version.
func keepSupported(versions []Version, current Version, isSupported func(Version) bool) []Version {
	versions = versions[:lastIndexFunc(versions, isSupported)+1]

	next := slices.IndexFunc(versions, func(version Version) bool {
		return version.Major != current.Major || version.Minor != current.Minor
	})
	if next > 0 && versions[next].Minor == current.Minor+1 &&
		!isSupported(versions[next-1]) && isSupported(versions[next]) {
		return versions[next:]
	}

	return versions
}

// lastIndexFunc returns the index of the last version accept allows, or -1.
func lastIndexFunc(versions []Version, accept func(Version) bool) int {
	for i, version := range slices.Backward(versions) {
		if accept(version) {
			return i
		}
	}

	return -1
}

// newestPatches turns ascending versions into upgrade steps, one per minor version.
func newestPatches(imageRef string, versions []Version) []UpgradeStep {
	steps := make([]UpgradeStep, 0, len(versions))

	for _, version := range versions {
		step := UpgradeStep{Version: version, ImageRef: imageRef + ":" + version.Original}

		if last := len(steps) - 1; last >= 0 &&
			steps[last].Version.Major == version.Major &&
			steps[last].Version.Minor == version.Minor {
			steps[last] = step
		} else {
			steps = append(steps, step)
		}
	}

	return steps
}
