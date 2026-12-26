// Package netretry provides shared retry utilities for transient network errors
// across Kubernetes client packages (Docker, Helm, etc.).
package netretry

import (
	"regexp"
	"strings"
	"time"
)

// transientTextPatterns contains fixed substrings for HTTP, TCP-level, and
// malformed-download transient errors. Declared at package level to avoid slice
// allocation on every IsRetryable call.
//
//nolint:gochecknoglobals // avoids per-call slice allocation in hot retry path
var transientTextPatterns = []string{
	"Too Many Requests",
	"Internal Server Error", "Bad Gateway",
	"Service Unavailable", "Gateway Timeout",
	"connection reset by peer", "connection refused",
	"i/o timeout", "TLS handshake timeout",
	"unexpected EOF", "no such host",
	"context deadline exceeded",
	// Malformed/truncated downloaded document: a flaky upstream (e.g. a CDN or
	// GitHub Pages) momentarily serving a partial Helm repository index.yaml
	// surfaces as a YAML->JSON conversion failure. A repository index is
	// server-generated, valid YAML, so a parse failure on the downloaded copy is
	// a transient truncation rather than a genuine config error — retry it. This
	// is specific to the sigs.k8s.io/yaml conversion wrapper used for downloaded
	// indexes/manifests; plain "yaml: unmarshal errors" (invalid user values)
	// lack this prefix and stay non-retryable. See #5257.
	"error converting YAML to JSON",
}

// httpStatusCodePattern matches HTTP 429 and 5xx status codes at word boundaries
// to avoid false positives on port numbers like ":5000".
var httpStatusCodePattern = regexp.MustCompile(`\b(429|5\d{2})\b`)

// streamIDPattern matches the number of an HTTP/2 stream, such as "stream ID 543" or
// "LastStreamID=543", which is no status code. Without this, a broken answer to a write could be
// repeated by chance.
var streamIDPattern = regexp.MustCompile(`(?:stream ID |LastStreamID=)\d+`)

// expiredRedirectPattern matches HTTP 618, the non-standard status GitHub answers when
// it redirects a release download to a signed address that has already expired. A new
// request gets a fresh address. HTTP/2 drops the "jwt:expired" reason text, so only the
// status is matched, in the two shapes our downloaders report it: Helm's chart getter
// and the Gateway API CRD fetch. An expired credential stays non-retryable. See #8685.
var expiredRedirectPattern = regexp.MustCompile(
	`(?:failed to fetch \S+ |unexpected HTTP status): 618\b`,
)

// redirectLimitPattern matches Go's HTTP client redirect limit errors
// (e.g., "stopped after 10 redirects").
var redirectLimitPattern = regexp.MustCompile(`stopped after \d+ redirects`)

// gaveUpPattern matches the error go-retryablehttp returns when a server answered every
// attempt with 429 or 5xx. It names neither the status nor a cause. When a cause follows
// ("attempt(s): ..."), that cause decides, because it can be permanent, such as an
// untrusted certificate. See #9060.
var gaveUpPattern = regexp.MustCompile(`giving up after \d+ attempt\(s\)(?:[^:]|$)`)

// bareEOFPattern matches a plain io.EOF surfacing as an error detail. A
// truncated schema-registry fetch can end as io.EOF ("EOF") rather than
// io.ErrUnexpectedEOF ("unexpected EOF"), and the "unexpected EOF" substring
// above does not cover it — which reds a whole validation run on a transient
// fetch (CI - KSail on main, a9849b6d30).
//
// Anchoring on start-or-": " keeps this to a detail-position EOF (the shape
// produced by error wrapping and by the kubeconform client's per-resource
// formatting) so prose that merely mentions EOF, and words such as "EOFError",
// stay non-retryable.
//
// The trailing alternation requires EOF to END its detail segment, which is what
// a bare io.EOF looks like once stringified. Prose keeps going ("invalid values:
// EOF is not allowed"), so requiring a terminator is what separates the two. The
// three terminators are the only ways a detail segment ends here: end of message,
// kubeconform's "; " join between failing resources (processResults), and its
// " (from <source>)" attribution suffix (formatFailure).
var bareEOFPattern = regexp.MustCompile(`(?:^|: )EOF(?:$|; | \(from )`)

// IsRetryable returns true if the error indicates a transient network error
// that should be retried. This covers HTTP 429 and 5xx status codes, TCP-level
// errors such as connection resets, timeouts, and unexpected EOF, a bare io.EOF
// surfacing as an error detail (a truncated fetch), an expired GitHub download
// redirect, and a truncated/malformed downloaded document (e.g. a partially-served
// Helm repository index) surfaced as a YAML->JSON conversion failure.
// Callers that need to handle additional domain-specific transient errors (e.g.,
// Copilot auth "fetch failed") should augment this function with a local helper.
func IsRetryable(err error) bool {
	if err == nil {
		return false
	}

	errMsg := err.Error()

	// HTTP status text patterns and TCP-level transient network errors.
	for _, pattern := range transientTextPatterns {
		if strings.Contains(errMsg, pattern) {
			return true
		}
	}

	// Match HTTP 429/5xx numeric codes at word boundaries to avoid false positives
	// on port numbers like ":5000". Uses regexp for precise matching.
	if httpStatusCodePattern.MatchString(streamIDPattern.ReplaceAllString(errMsg, "")) {
		return true
	}

	// Match a bare io.EOF surfacing as an error detail (truncated fetch).
	if bareEOFPattern.MatchString(errMsg) {
		return true
	}

	// Match a download that kept getting 429 or 5xx answers.
	if gaveUpPattern.MatchString(errMsg) {
		return true
	}

	// Match an expired GitHub download redirect.
	if expiredRedirectPattern.MatchString(errMsg) {
		return true
	}

	// Match redirect limit errors (e.g., "stopped after 10 redirects").
	return redirectLimitPattern.MatchString(errMsg)
}

// ExponentialDelay returns the delay for the given retry attempt
// using exponential backoff.
// Uses the formula: min(baseWait * 2^(attempt-1), maxWait).
func ExponentialDelay(
	attempt int,
	baseWait, maxWait time.Duration,
) time.Duration {
	if attempt <= 0 {
		attempt = 1
	}

	// Cap the exponent to avoid excessively large shifts and ensure predictable behavior
	// for very large attempt values. Beyond this, the delay is effectively saturated at maxWait.
	const maxExponent = 30
	if attempt-1 > maxExponent {
		return maxWait
	}

	delay := baseWait * time.Duration(1<<(attempt-1))

	return min(delay, maxWait)
}
