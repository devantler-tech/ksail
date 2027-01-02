package kubeconform

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/yannh/kubeconform/pkg/loader"
	"github.com/yannh/kubeconform/pkg/registry"
	"github.com/yannh/kubeconform/pkg/resource"
	"github.com/yannh/kubeconform/pkg/validator"
	"golang.org/x/sync/singleflight"
	"sigs.k8s.io/yaml"
)

// errSchemaRefused is returned when a location did not say whether it has a schema.
var errSchemaRefused = errors.New("schema could not be loaded")

// errSchemaUnusable is returned when a location has a file that is no usable schema.
var errSchemaUnusable = errors.New("not a usable schema")

// errSchemaNotFound is returned when no location has a schema.
var errSchemaNotFound = errors.New("could not find schema")

// schemaSource is one schema location.
type schemaSource struct {
	location string
	registry registry.Registry
	// references loads the files that a schema refers to.
	references jsonschema.URLLoader
	cacheDir   string
	// engine validates against this location only.
	engine validator.Validator
	// answers holds what the location said about a type: nil when it has the schema,
	// errSchemaNotFound when it does not, and errSchemaRefused when it did not say.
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
	// all holds every location, to forget its refusals.
	all []*schemaSource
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

	files := c.newSchemaDownloader(opts, location)

	schemas, err := newSchemaRegistry(location, cacheDir, opts.Strict, files)
	if err != nil {
		return nil, err
	}

	engine, err := validator.New([]string{location}, engineOptions(opts, cacheDir))
	if err != nil {
		return nil, fmt.Errorf("failed to create validator: %w", err)
	}

	return &schemaSource{
		location: location,
		registry: schemas,
		cacheDir: cacheDir,
		references: jsonschema.SchemeURLLoader{
			"file": jsonschema.FileLoader{}, "http": files, "https": files,
		},
		engine:  engine,
		answers: map[string]error{},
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
	return v.validateResource(context.Background(), res)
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
		results = append(results, v.validateResource(ctx, res))
	}

	return results
}

// Validate validates every resource in the stream.
func (v *sourceValidator) Validate(filename string, reader io.ReadCloser) []validator.Result {
	return v.ValidateWithContext(context.Background(), filename, reader)
}

func (v *sourceValidator) validateResource(
	ctx context.Context,
	res resource.Resource,
) validator.Result {
	sig, err := signature(res)
	if err != nil || isSkippedKind(v.skipKinds, sig) {
		return v.withoutSchema.ValidateResource(res)
	}

	missing := v.missing(sig)
	if missing != nil && missing.known(sig) {
		return v.validateFrom(ctx, v.known, res, sig)
	}

	result := v.validateFrom(ctx, v.sources(sig), res, sig)
	if missing != nil && result.Status == validator.Skipped {
		missing.remember(sig)
	}

	return result
}

// forgetRefusals makes the next attempt ask again where a location refused, unless it asked
// to wait beyond the download budget.
func (v *sourceValidator) forgetRefusals() {
	for _, source := range v.all {
		maps.DeleteFunc(source.answers, func(_ string, answer error) bool {
			return errors.Is(answer, errSchemaRefused) && !errors.Is(answer, errSchemaRetryDeferred)
		})
	}
}

// validateFrom asks the sources in order. When one refuses, a later one may still have the
// schema. Without any, a refusal is an error: the type may have a schema after all.
func (v *sourceValidator) validateFrom(
	ctx context.Context,
	sources []*schemaSource,
	res resource.Resource,
	sig *resource.Signature,
) validator.Result {
	var refused error

	for _, source := range sources {
		err := v.lookup(ctx, source, sig)
		if errors.Is(err, errSchemaNotFound) {
			continue
		}

		if err != nil {
			refused = errors.Join(refused, err)

			if v.refreshing || ctx.Err() != nil {
				break
			}

			continue
		}

		result := source.engine.ValidateResource(res)

		switch {
		case result.Status == validator.Skipped:
			// lookup checked the schema, so this should not happen. It must not pass unchecked.
			refused = errors.Join(refused, errSchemaUnusable)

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
// at the same time share one download. A cancelled one stops waiting for it.
func (v *sourceValidator) lookup(
	ctx context.Context,
	source *schemaSource,
	sig *resource.Signature,
) error {
	name := sig.Version + "\n" + sig.Kind

	answer, asked := source.answers[name]
	if asked {
		return answer
	}

	// A cancelled validation must not start a download that outlives it.
	if ctx.Err() != nil {
		return fmt.Errorf("look for schema: %w", ctx.Err())
	}

	download := v.downloads.DoChan(
		v.downloadKey+"\n"+source.location+"\n"+name,
		func() (any, error) {
			return nil, source.load(sig)
		},
	)

	var err error

	select {
	case <-ctx.Done():
		return fmt.Errorf("wait for schema: %w", ctx.Err())
	case result := <-download:
		err = result.Err
	}

	if err != nil && !errors.Is(err, errSchemaNotFound) {
		err = refusal(err)
	}

	source.answers[name] = err

	return err
}

// load makes sure that the location has a schema that the engine can use. The engine skips a
// resource when it cannot use the schema, and does not say why.
func (s *schemaSource) load(sig *resource.Signature) error {
	path, schema, err := s.registry.DownloadSchema(sig.Kind, sig.Version, schemaKubernetesVersion)
	if lacks(err) {
		return errSchemaNotFound
	}

	if err != nil && !strings.Contains(err.Error(), path) {
		err = fmt.Errorf("%w: %s: %w", errSchemaUnusable, path, err)
	}

	references := referenceLoader{URLLoader: s.references, loaded: map[string]any{}}

	if err == nil {
		err = compileSchema(path, schema, references)
	}

	if err != nil {
		// The downloader saves every answer. A broken one must not fail later runs too.
		for _, file := range references.brokenFiles(path, err) {
			_ = os.Remove(cachedSchemaPath(s.cacheDir, file))
		}
	}

	return err
}

// referenceLoader remembers the files that a schema refers to, directly or through another file.
type referenceLoader struct {
	jsonschema.URLLoader

	loaded map[string]any
}

// Load loads one file.
func (l referenceLoader) Load(address string) (any, error) {
	file, err := l.URLLoader.Load(address)
	if err != nil {
		return nil, err //nolint:wrapcheck // The library adds the address.
	}

	l.loaded[address] = file

	return file, nil
}

// brokenFiles returns the addresses of the files that can make a schema unusable. That can be one
// the schema refers to. When a part of that file is missing, a file that asks for the part can be
// wrong too. The other files stay in the cache, because other schemas can need them.
func (l referenceLoader) brokenFiles(path string, err error) []string {
	var (
		failed  *jsonschema.LoadURLError
		invalid *jsonschema.SchemaValidationError
		missing *jsonschema.JSONPointerNotFoundError
		anchor  *jsonschema.AnchorNotFoundError
	)

	switch {
	case errors.As(err, &failed):
		return []string{withoutFragment(failed.URL)}
	case errors.As(err, &invalid):
		return []string{withoutFragment(invalid.URL)}
	case errors.As(err, &missing):
		return append(l.askingFor(missing.URL), withoutFragment(path), withoutFragment(missing.URL))
	case errors.As(err, &anchor):
		return append(
			l.askingFor(anchor.Reference),
			withoutFragment(path),
			withoutFragment(anchor.URL),
		)
	default:
		return []string{withoutFragment(path)}
	}
}

// askingFor returns the loaded files with a reference to the same part of a file. It compares only
// the part, because a schema can change the address that its references start from.
func (l referenceLoader) askingFor(missing string) []string {
	var files []string

	for address, file := range l.loaded {
		if refersTo(file, fragment(missing)) {
			files = append(files, withoutFragment(address))
		}
	}

	return files
}

// refersTo reports whether a schema, or one inside it, has a reference to this part of a file.
func refersTo(schema any, part string) bool {
	switch value := schema.(type) {
	case map[string]any:
		reference, isText := value["$ref"].(string)
		if isText && fragment(reference) == part {
			return true
		}

		for _, inner := range value {
			if refersTo(inner, part) {
				return true
			}
		}
	case []any:
		return slices.ContainsFunc(value, func(inner any) bool { return refersTo(inner, part) })
	}

	return false
}

// fragment returns the part of a file that an address names. Two addresses can escape it differently.
func fragment(address string) string {
	_, part, _ := strings.Cut(address, "#")

	plain, err := url.PathUnescape(part)
	if err != nil {
		return part
	}

	return plain
}

func withoutFragment(address string) string {
	file, _, _ := strings.Cut(address, "#")

	return file
}

// lacks reports whether the location answered that it has no schema. The downloader uses the same
// error type for an answer that is no JSON, so only the text tells them apart. If a new version
// words it differently, validation fails instead of skipping the resource.
func lacks(err error) bool {
	notFound := &loader.NotFoundError{}

	return errors.As(err, &notFound) &&
		(strings.HasPrefix(err.Error(), "could not find schema at ") ||
			strings.HasPrefix(err.Error(), "could not open file "))
}

// compileSchema loads the files that a schema refers to, and checks that it is a schema.
func compileSchema(path string, schema any, files jsonschema.URLLoader) error {
	if schema == nil {
		return fmt.Errorf("%w: %s is empty", errSchemaUnusable, path)
	}

	compiler := jsonschema.NewCompiler()
	compiler.UseLoader(files)
	compiler.DefaultDraft(jsonschema.Draft4)

	err := compiler.AddResource(path, schema)
	if err == nil {
		_, err = compiler.Compile(path)
	}

	if err != nil {
		return fmt.Errorf("%w: %w", errSchemaUnusable, err)
	}

	return nil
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

// signature reads a resource's signature like the engine does. Resource.Signature is stricter:
// it fails on a name that is no text, and the resource would then get no schema.
func signature(res resource.Resource) (*resource.Signature, error) {
	var content map[string]any

	err := yaml.Unmarshal(res.Bytes, &content)
	if err != nil {
		return nil, fmt.Errorf("read resource: %w", err)
	}

	// A new resource has no cached signature, which would make the engine skip its own checks.
	unread := resource.Resource{Bytes: res.Bytes}

	sig, err := unread.SignatureFromMap(content)
	if err != nil {
		return nil, fmt.Errorf("read signature: %w", err)
	}

	return sig, nil
}

// isSkippedKind reports whether the caller excluded a type.
func isSkippedKind(skipKinds []string, sig *resource.Signature) bool {
	return slices.Contains(skipKinds, sig.Kind) ||
		slices.Contains(skipKinds, sig.GroupVersionKind())
}
