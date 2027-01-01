package kubeconform

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/go-retryablehttp"
	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/yannh/kubeconform/pkg/cache"
	"github.com/yannh/kubeconform/pkg/loader"
	"github.com/yannh/kubeconform/pkg/registry"
)

const (
	// defaultSchemaDownloadLimit is how long one schema may take, with the retries.
	defaultSchemaDownloadLimit = time.Minute
	// schemaDownloadRetries is how often a refused download is tried again, like in the engine.
	schemaDownloadRetries = 2

	// engineDefaultLocation is the engine's own name for the registry of Kubernetes' schemas.
	engineDefaultLocation = "default"
	// addressPrefix makes the engine take a web address for a file, which never exists. It then
	// works out the address of a schema without downloading it.
	addressPrefix = ".ksail-no-schema/"
)

var (
	errSchemaDownloadSlow = errors.New("the server did not deliver it in time")
	errSchemaServerSlow   = errors.New(
		"this server timed out at this schema location, so KSail does not ask it again in this run",
	)
	errSchemaDownloadStatus = errors.New("unexpected answer")
	errSchemaRetryDeferred  = errors.New(
		"the server asked to wait beyond the remaining download time",
	)
)

type schemaServer struct {
	location string
	host     string
}

// slowServers remembers which servers did not finish a download in time for each location.
// Another location on the same host can still have the schema.
type slowServers struct {
	servers sync.Map
}

func (s *slowServers) add(server schemaServer) { s.servers.Store(server, true) }

func (s *slowServers) has(server schemaServer) bool {
	_, slow := s.servers.Load(server)

	return slow
}

// schemaDownloader loads schemas from the web into the engine's cache. The engine can do that too,
// but it waits forever for a server that does not finish its answer.
type schemaDownloader struct {
	client   *http.Client
	saved    cache.Cache
	limit    time.Duration
	slow     *slowServers
	location string
}

// newSchemaHTTPClient tries refused downloads again.
func newSchemaHTTPClient() *http.Client {
	client := retryablehttp.NewClient()
	client.RetryMax = schemaDownloadRetries
	client.CheckRetry = schemaRetryPolicy
	client.Logger = nil

	return client.StandardClient()
}

func schemaRetryPolicy(ctx context.Context, response *http.Response, err error) (bool, error) {
	retry, policyErr := retryablehttp.DefaultRetryPolicy(ctx, response, err)
	if policyErr != nil {
		return retry, fmt.Errorf("check schema retry: %w", policyErr)
	}

	return retry && !schemaRetryAfterExceedsBudget(ctx, response), nil
}

func schemaRetryAfterExceedsBudget(ctx context.Context, response *http.Response) bool {
	deadline, bounded := ctx.Deadline()
	if !bounded {
		return false
	}

	// With ordinary backoff set to zero, only Retry-After supplies a delay. Keep the
	// HTTP response if the requested wait would consume the rest of the download budget.
	wait := retryablehttp.DefaultBackoff(0, 0, 0, response)

	return wait > 0 && wait >= time.Until(deadline)
}

func (c *Client) newSchemaDownloader(opts *ValidationOptions, location string) *schemaDownloader {
	slow := &c.slowServers

	// Refresh clients share timeouts for the same location and server.
	if opts.schemaRefresh != nil {
		slow = &opts.schemaRefresh.slowServers
	}

	return &schemaDownloader{
		client:   c.schemaHTTP,
		saved:    cache.NewOnDiskCache(opts.cacheDirectory()),
		limit:    c.schemaDownloadLimit,
		slow:     slow,
		location: location,
	}
}

// Load returns the saved schema, or downloads and saves it. The errors read like the engine's.
func (d *schemaDownloader) Load(address string) (any, error) {
	saved, err := d.saved.Get(address)
	if content, ok := saved.([]byte); err == nil && ok {
		return parseSchema(content)
	}

	content, err := d.download(address)
	if err != nil {
		return nil, err
	}

	err = d.saved.Set(address, content)
	if err != nil {
		return nil, fmt.Errorf("save schema: %w", err)
	}

	return parseSchema(content)
}

// download asks the server, unless it took too long for this location before.
func (d *schemaDownloader) download(address string) ([]byte, error) {
	parsed, err := url.Parse(address)
	if err != nil {
		return nil, fmt.Errorf("failed downloading schema at %s: %w", address, err)
	}

	server := schemaServer{location: d.location, host: parsed.Host}
	if d.slow.has(server) {
		return nil, fmt.Errorf(
			"failed downloading schema at %s: %w", address, errSchemaServerSlow,
		)
	}

	ctx, cancel := context.WithTimeout(context.Background(), d.limit)
	defer cancel()

	content, err := d.request(ctx, address)
	if err != nil && ctx.Err() != nil && !errors.Is(err, errSchemaRetryDeferred) {
		d.slow.add(server)

		return nil, fmt.Errorf(
			"failed downloading schema at %s: %w (limit: %s)",
			address,
			errSchemaDownloadSlow,
			d.limit,
		)
	}

	return content, err
}

func (d *schemaDownloader) request(ctx context.Context, address string) ([]byte, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, fmt.Errorf("failed downloading schema at %s: %w", address, err)
	}

	response, err := d.client.Do(request)
	if err != nil {
		return nil, fmt.Errorf("failed downloading schema at %s: %w", address, err)
	}

	defer func() { _ = response.Body.Close() }()

	switch response.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		//nolint:err113 // lacks recognises this error by its type and text, like the engine's own.
		return nil, loader.NewNotFoundError(fmt.Errorf("could not find schema at %s", address))
	default:
		statusErr := errSchemaDownloadStatus
		if schemaRetryAfterExceedsBudget(ctx, response) {
			statusErr = errSchemaRetryDeferred
		}

		return nil, fmt.Errorf(
			"error while downloading schema at %s - %w: received HTTP status %d",
			address, statusErr, response.StatusCode,
		)
	}

	content, err := io.ReadAll(response.Body)
	if err != nil {
		return nil, fmt.Errorf("failed parsing schema from %s: %w", address, err)
	}

	return content, nil
}

func parseSchema(content []byte) (any, error) {
	schema, err := jsonschema.UnmarshalJSON(bytes.NewReader(content))
	if err != nil {
		return nil, fmt.Errorf("read schema: %w", err)
	}

	return schema, nil
}

// webSchemas is a schema location on the web.
type webSchemas struct {
	addresses registry.Registry
	files     *schemaDownloader
}

// newSchemaRegistry prepares the lookup of schemas in a location. The addresses must be those that
// the engine works out, because it reads the schemas from the cache by address.
func newSchemaRegistry(
	location, cacheDir string, strict bool, files *schemaDownloader,
) (registry.Registry, error) {
	if location == engineDefaultLocation {
		location = registryBaseURL + registryPathTemplate
	}

	web := strings.HasPrefix(location, "http")
	if web {
		location = addressPrefix + location
	}

	schemas, err := registry.New(location, cacheDir, strict, false, false)
	if err != nil {
		return nil, fmt.Errorf("schema location: %w", err)
	}

	if web {
		return &webSchemas{addresses: schemas, files: files}, nil
	}

	return schemas, nil
}

// DownloadSchema returns the address and the schema of a type.
func (w *webSchemas) DownloadSchema(kind, version, kubernetes string) (string, any, error) {
	// This fails in any case, because there is no such file. Only the address counts.
	path, _, _ := w.addresses.DownloadSchema(kind, version, kubernetes)
	address := strings.TrimPrefix(path, addressPrefix)

	schema, err := w.files.Load(address)

	return address, schema, err
}
