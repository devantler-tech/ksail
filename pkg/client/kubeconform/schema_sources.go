package kubeconform

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/yannh/kubeconform/pkg/loader"
	"github.com/yannh/kubeconform/pkg/registry"
	"github.com/yannh/kubeconform/pkg/resource"
	"github.com/yannh/kubeconform/pkg/validator"
	"golang.org/x/sync/singleflight"
)

// errSchemaRefused is returned when a location did not say whether it has a schema.
var errSchemaRefused = errors.New("schema could not be downloaded")

// errSchemaNotFound is returned when no location has a schema.
var errSchemaNotFound = errors.New("could not find schema")

// schemaSource is one schema location.
type schemaSource struct {
	location string
	registry registry.Registry
	// engine validates against this location only.
	engine validator.Validator
	// answers holds what the location said about a type: nil when it has the schema, and
	// errSchemaNotFound when it does not. A refusal is not kept, so a retry asks again.
	answers map[string]error
}

// sourceValidator looks for a schema in one location after another. The engine can do that
// too, but it stops at the first location that refuses a request, although a later one or the
// cache may have the schema.
type sourceValidator struct {
	// sources returns the locations for a type, in order.
	sources func(sig *resource.Signature) []*schemaSource
	// missing returns the memory of types without a schema, or nil when each type must be
	// looked up. known then returns the locations that are still asked.
	missing func(sig *resource.Signature) *missingSchemas
	known   []*schemaSource
	// withoutSchema makes only the checks that need no schema.
	withoutSchema validator.Validator

	downloads     *singleflight.Group
	downloadKey   string
	skipKinds     []string
	ignoreMissing bool
	// refreshing asks for the current schemas, so another location cannot stand in for one that
	// refuses.
	refreshing bool
}

// newSource prepares one schema location.
func (c *Client) newSource(opts *ValidationOptions, location string) (*schemaSource, error) {
	cacheDir := opts.cacheDirectory()

	err := os.MkdirAll(cacheDir, schemaCacheDirPerm)
	if err != nil {
		return nil, fmt.Errorf("create schema cache directory: %w", err)
	}

	schemas, err := registry.New(location, cacheDir, opts.Strict, false, false)
	if err != nil {
		return nil, fmt.Errorf("schema location: %w", err)
	}

	engine, err := validator.New([]string{location}, engineOptions(opts, cacheDir))
	if err != nil {
		return nil, fmt.Errorf("failed to create validator: %w", err)
	}

	return &schemaSource{
		location: location, registry: schemas, engine: engine, answers: map[string]error{},
	}, nil
}

// engineOptions lets the engine skip what it has no schema for. sourceValidator decides then.
func engineOptions(opts *ValidationOptions, cacheDir string) validator.Opts {
	skipKinds := make(map[string]struct{}, len(opts.SkipKinds))
	for _, kind := range opts.SkipKinds {
		skipKinds[kind] = struct{}{}
	}

	return validator.Opts{
		SkipKinds:            skipKinds,
		RejectKinds:          map[string]struct{}{},
		KubernetesVersion:    schemaKubernetesVersion,
		Strict:               opts.Strict,
		IgnoreMissingSchemas: true,
		Cache:                cacheDir,
	}
}

// newSourceValidator creates a validator that has no locations yet.
func (c *Client) newSourceValidator(opts *ValidationOptions) (*sourceValidator, error) {
	// The engine restores its own registries for an empty list, so their place is taken by a
	// location that never has a schema.
	nothing, err := c.newSource(opts, noSchemaLocation)
	if err != nil {
		return nil, err
	}

	return &sourceValidator{
		missing:       func(*resource.Signature) *missingSchemas { return nil },
		withoutSchema: nothing.engine,
		downloads:     &c.downloads,
		downloadKey:   strconv.FormatBool(opts.Strict) + "\n" + opts.cacheDirectory(),
		skipKinds:     opts.SkipKinds,
		ignoreMissing: opts.IgnoreMissingSchemas,
		refreshing:    opts.schemaRefresh != nil,
	}, nil
}

// ValidateResource validates against the first location that has a usable schema.
func (v *sourceValidator) ValidateResource(res resource.Resource) validator.Result {
	// Signature caches its lenient result, and a cached one makes the engine skip
	// its own strict checks. Read it from a copy.
	probe := res

	sig, err := probe.Signature()
	if err != nil || sig == nil || isSkippedKind(v.skipKinds, sig) {
		return v.withoutSchema.ValidateResource(res)
	}

	missing := v.missing(sig)
	if missing != nil && missing.known(sig) {
		return v.validateFrom(v.known, res, sig)
	}

	result := v.validateFrom(v.sources(sig), res, sig)
	if missing != nil && result.Status == validator.Skipped {
		missing.remember(sig)
	}

	return result
}

// ValidateWithContext validates every resource in the stream, expanding lists
// like the wrapped engine does.
func (v *sourceValidator) ValidateWithContext(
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
func (v *sourceValidator) Validate(filename string, reader io.ReadCloser) []validator.Result {
	return v.ValidateWithContext(context.Background(), filename, reader)
}

// validateFrom asks the sources in order. When one refuses, a later one may still have the
// schema. Without any, a refusal is an error: the type may have a schema after all.
func (v *sourceValidator) validateFrom(
	sources []*schemaSource,
	res resource.Resource,
	sig *resource.Signature,
) validator.Result {
	var refused error

	for _, source := range sources {
		err := v.lookup(source, sig)
		if errors.Is(err, errSchemaNotFound) {
			continue
		}

		if err != nil {
			refused = errors.Join(refused, err)

			if v.refreshing {
				break
			}

			continue
		}

		result := source.engine.ValidateResource(res)

		switch {
		case result.Status == validator.Skipped:
			// The location has a file, but it is no usable schema.
			continue
		case result.Status != validator.Valid && refused != nil:
			// A later schema can be older, so it must not reject what the first might accept.
			result.Status = validator.Error
			result.Err = fmt.Errorf(
				"%w; a later schema location rejects it: %w",
				refused,
				result.Err,
			)
		}

		return result
	}

	return v.validateWithoutSchema(res, sig, refused)
}

// validateWithoutSchema reports a resource for which no location had a usable schema.
func (v *sourceValidator) validateWithoutSchema(
	res resource.Resource,
	sig *resource.Signature,
	refused error,
) validator.Result {
	result := v.withoutSchema.ValidateResource(res)
	if result.Status != validator.Skipped {
		return result
	}

	if refused != nil {
		return validator.Result{Resource: res, Status: validator.Error, Err: refused}
	}

	if !v.ignoreMissing {
		return validator.Result{
			Resource: res,
			Status:   validator.Error,
			Err:      fmt.Errorf("%w for %s", errSchemaNotFound, sig.Kind),
		}
	}

	return result
}

// lookup makes sure that the location's schema for a type is in the cache. Validations that run
// at the same time share one download.
func (v *sourceValidator) lookup(source *schemaSource, sig *resource.Signature) error {
	name := sig.Version + "\n" + sig.Kind

	answer, asked := source.answers[name]
	if asked {
		return answer
	}

	_, err, _ := v.downloads.Do(
		v.downloadKey+"\n"+source.location+"\n"+name,
		func() (any, error) {
			_, _, err := source.registry.DownloadSchema(
				sig.Kind, sig.Version, schemaKubernetesVersion,
			)

			return nil, err //nolint:wrapcheck // Classified below.
		},
	)

	notFound := &loader.NotFoundError{}

	switch {
	case err == nil:
	case errors.As(err, &notFound):
		err = errSchemaNotFound
	default:
		return refusal(err)
	}

	source.answers[name] = err

	return err
}

// refusal explains a failed download. The downloader leaves out the reason when the server kept
// answering, but with a refusal or an error of its own. It names every other reason.
func refusal(err error) error {
	if strings.HasSuffix(err.Error(), "attempt(s)") {
		return fmt.Errorf(
			"%w (the server kept answering with HTTP 429 or 5xx): %w",
			errSchemaRefused,
			err,
		)
	}

	return fmt.Errorf("%w: %w", errSchemaRefused, err)
}

// isSkippedKind reports whether the caller excluded a type.
func isSkippedKind(skipKinds []string, sig *resource.Signature) bool {
	return slices.Contains(skipKinds, sig.Kind) ||
		slices.Contains(skipKinds, sig.GroupVersionKind())
}
