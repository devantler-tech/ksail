//nolint:gochecknoglobals // export_test.go pattern requires a global to expose the internal seam.
package kubeconform

import (
	"slices"
	"time"

	"github.com/hashicorp/go-retryablehttp"
)

// ValidateWithRetry exposes validateWithRetry for black-box tests.
var ValidateWithRetry = (*Client).validateWithRetry

// SplitDocumentsForValidation exposes splitDocumentsForValidation for black-box tests.
var SplitDocumentsForValidation = splitDocumentsForValidation

// FormatFailure exposes formatFailure so black-box tests can assert the
// resource-identity prefixing across the namespaced, cluster-scoped, and
// no-signature branches without depending on kubeconform's status flow.
var FormatFailure = formatFailure

// SetRetryConfig overrides the internal retry-tuning fields for black-box tests.
func (c *Client) SetRetryConfig(maxAttempts int, baseWait, maxWait time.Duration) {
	c.maxRetryAttempts = maxAttempts
	c.retryBaseWait = baseWait
	c.retryMaxWait = maxWait

	// Each validation attempt also retries the HTTP download. Scale its initial
	// wait without changing the transport, retry policy or number of requests.
	transport, ok := c.schemaHTTP.Transport.(*retryablehttp.RoundTripper)
	if !ok {
		panic("SetRetryConfig requires the schema downloader's retryable transport")
	}

	transport.Client.RetryWaitMin = baseWait
}

// SetCatalogBaseURL points the lookup of custom resource schemas at a test server.
func (c *Client) SetCatalogBaseURL(url string) {
	c.catalogBaseURL = url
}

// CatalogBaseURL exposes where custom resource schemas are looked up.
func (c *Client) CatalogBaseURL() string {
	return c.catalogBaseURL
}

// KubernetesGroups returns a copy of the API groups that ship with Kubernetes.
func KubernetesGroups() []string {
	return slices.Clone(kubernetesGroups())
}

// SetRegistryBaseURL points the lookup of Kubernetes' own schemas at a test server.
func (c *Client) SetRegistryBaseURL(url string) {
	c.registryBaseURL = url
}

// MaxRetryAttempts exposes maxRetryAttempts for black-box test assertions.
func (c *Client) MaxRetryAttempts() int {
	return c.maxRetryAttempts
}

// SetSchemaDownloadLimit sets how long one schema download may take.
func (c *Client) SetSchemaDownloadLimit(limit time.Duration) {
	c.schemaDownloadLimit = limit
}
