package netretry_test

import (
	"errors"
	"testing"
	"time"

	"github.com/devantler-tech/ksail/v7/pkg/client/netretry"
	"github.com/stretchr/testify/assert"
)

// Static test errors for retry tests.
// Error messages intentionally match real HTTP/network error patterns including capitalization.
var (
	errGeneric            = errors.New("something went wrong")
	errNotFound           = errors.New("404 Not Found")
	errBadRequest         = errors.New("400 Bad Request")
	errUnauthorized       = errors.New("unauthorized: authentication required")
	errConnectPort5000    = errors.New("connect to :5000")
	errDownload500        = errors.New("failed to download: 500")
	errInternalServer     = errors.New("server returned Internal Server Error")
	errUpstream502        = errors.New("upstream returned 502")
	errBadGateway         = errors.New("response: Bad Gateway error occurred")
	errStatusCode503      = errors.New("got status code 503")
	errServiceUnavailable = errors.New("response: Service Unavailable - try again later")
	errTimeout504         = errors.New("504 timeout from proxy")
	errGatewayTimeout     = errors.New("response: Gateway Timeout waiting for upstream")
	errWrapped500         = errors.New(
		"failed to download index: server returned 500 Internal Server Error",
	)
	errConnReset = errors.New(
		"read tcp 10.1.0.115:37414->98.84.224.111:443: read: connection reset by peer",
	)
	errConnRefused = errors.New(
		"dial tcp 127.0.0.1:443: connect: connection refused",
	)
	errIOTimeout = errors.New(
		"net/http: request canceled (Client.Timeout exceeded): i/o timeout",
	)
	errTLSTimeout    = errors.New("net/http: TLS handshake timeout")
	errUnexpectedEOF = errors.New("unexpected EOF")
	errNoSuchHost    = errors.New(
		"dial tcp: lookup charts.example.com: no such host",
	)
	errRateLimit429 = errors.New(
		"failed to fetch index: 429",
	)
	errTooManyRequests = errors.New(
		"response: Too Many Requests - rate limit exceeded",
	)
	errExpiredRedirect = errors.New(
		"failed to fetch https://github.com/example/charts/releases/download/v1/chart.tgz" +
			" : 618 jwt:expired",
	)
	errExpiredRedirectNoReason = errors.New(
		"fetch Gateway API CRDs: unexpected HTTP status: 618  downloading CRDs from " +
			"https://github.com/example/releases/download/v1/install.yaml",
	)
	errGaveUp = errors.New(
		"failed downloading schema at https://example.com/a.json: " +
			"GET https://example.com/a.json giving up after 3 attempt(s)",
	)
	errGaveUpPermanent = errors.New(
		"GET https://example.com/a.json giving up after 1 attempt(s): " +
			"tls: failed to verify certificate",
	)
	errStreamNumber = errors.New(
		"error when reading response body: stream error: stream ID 543; INTERNAL_ERROR",
	)
	errLastStreamNumber = errors.New(
		"http2: server sent GOAWAY and closed the connection; LastStreamID=543, ErrCode=NO_ERROR",
	)
	errLastStreamNumberAndStatus = errors.New("status 503: GOAWAY; LastStreamID=7")
	errStreamNumberAndStatus     = errors.New(
		"status 503: stream error: stream ID 7; INTERNAL_ERROR",
	)
	errUnrelated618      = errors.New("manifest too large: 618 bytes exceeds the limit")
	errExpiredCredential = errors.New("401 Unauthorized: jwt expired")
	errContextDeadline   = errors.New(
		"context deadline exceeded (Client.Timeout exceeded while awaiting headers)",
	)
	errRedirectLimit = errors.New(
		`get "https://ghcr.io/v2/token": stopped after 10 redirects`,
	)
	errStatus505 = errors.New("server error 505 HTTP Version Not Supported")
	errStatus599 = errors.New("got status code 599 from proxy")
	// Truncated/malformed Helm repository index served by a flaky upstream
	// (#5257): surfaces via the sigs.k8s.io/yaml conversion wrapper.
	errTruncatedIndex = errors.New(
		"failed to download repository index file: " +
			"error converting YAML to JSON: yaml: line 32: could not find expected ':'",
	)
	// Genuine invalid user-supplied values: a plain go-yaml unmarshal error with
	// no conversion-wrapper prefix — must stay non-retryable.
	errInvalidValuesYAML = errors.New(
		"yaml: unmarshal errors:\n  line 3: cannot unmarshal !!str `oops` into int",
	)
	// A truncated schema-registry fetch can surface as plain io.EOF ("EOF")
	// rather than io.ErrUnexpectedEOF ("unexpected EOF"). The kubeconform client
	// stringifies each failing result, so the io.EOF identity is gone by the time
	// the retry predicate sees it and only this text remains.
	errBareEOF        = errors.New("EOF")
	errKubeconformEOF = errors.New(
		"validate file /tmp/x/namespace.yaml: validation failed: Namespace/test-namespace: EOF",
	)
	// Same failure with formatFailure's " (from <source>)" attribution suffix,
	// so EOF is not the final token.
	errKubeconformEOFAttributed = errors.New(
		"validation failed: Namespace/test-namespace: EOF (from base)",
	)
	// Prose that merely mentions EOF is not a transient fetch failure and must
	// stay non-retryable — these pin the predicate against over-matching.
	errProseEOF    = errors.New("check EOF handling in the parser")
	errEOFPrefixed = errors.New("EOFError: malformed input")
	// Prose whose EOF sits in detail position but continues into more words.
	// A truncated fetch's io.EOF is the terminal token of its detail segment,
	// so a continuing sentence is prose and must stay non-retryable.
	errProseEOFAfterColon = errors.New("invalid values: EOF is not allowed")
	// processResults joins multiple failing resources with "; ", so a truncated
	// fetch's EOF is not the final token when a later resource fails differently.
	errKubeconformEOFJoined = errors.New(
		"validation failed: Namespace/a: EOF; Deployment/b: invalid schema",
	)
)

// isRetryableCase is one row of the IsRetryable truth table.
type isRetryableCase struct {
	name     string
	err      error
	expected bool
}

// isRetryableCases returns the IsRetryable truth table. It is a function rather
// than an inline literal so the table can grow without pushing the test body
// past the funlen limit.
func isRetryableCases() []isRetryableCase {
	return []isRetryableCase{
		// Non-retryable cases.
		{name: "nil error", err: nil, expected: false},
		{name: "generic error", err: errGeneric, expected: false},
		{name: "404 not found", err: errNotFound, expected: false},
		{name: "400 bad request", err: errBadRequest, expected: false},
		{name: "auth error", err: errUnauthorized, expected: false},
		{name: "port 5000 not matched", err: errConnectPort5000, expected: false},
		// HTTP 5xx codes.
		{name: "500 code", err: errDownload500, expected: true},
		{name: "500 text", err: errInternalServer, expected: true},
		{name: "502 code", err: errUpstream502, expected: true},
		{name: "502 text", err: errBadGateway, expected: true},
		{name: "503 code", err: errStatusCode503, expected: true},
		{name: "503 text", err: errServiceUnavailable, expected: true},
		{name: "504 code", err: errTimeout504, expected: true},
		{name: "504 text", err: errGatewayTimeout, expected: true},
		{name: "wrapped 500", err: errWrapped500, expected: true},
		// TCP-level transient errors.
		{name: "connection reset by peer", err: errConnReset, expected: true},
		{name: "connection refused", err: errConnRefused, expected: true},
		{name: "i/o timeout", err: errIOTimeout, expected: true},
		{name: "TLS handshake timeout", err: errTLSTimeout, expected: true},
		{name: "unexpected EOF", err: errUnexpectedEOF, expected: true},
		{name: "no such host", err: errNoSuchHost, expected: true},
		// HTTP 429 rate-limit errors.
		{name: "429 code", err: errRateLimit429, expected: true},
		{name: "429 text", err: errTooManyRequests, expected: true},
		// Context deadline exceeded.
		{name: "context deadline exceeded", err: errContextDeadline, expected: true},
		// Expired GitHub download redirect (#8685), and the credential it must not match.
		{name: "expired download redirect", err: errExpiredRedirect, expected: true},
		{name: "expired redirect, no reason", err: errExpiredRedirectNoReason, expected: true},
		{name: "gave up on 429 or 5xx answers", err: errGaveUp, expected: true},
		{name: "gave up for a permanent cause", err: errGaveUpPermanent, expected: false},
		{name: "unrelated 618 not retried", err: errUnrelated618, expected: false},
		{name: "expired credential not retried", err: errExpiredCredential, expected: false},
		// HTTP redirect limit errors.
		{name: "stopped after redirects", err: errRedirectLimit, expected: true},
		// Extended 5xx codes beyond original 500–504 range.
		{name: "505 code", err: errStatus505, expected: true},
		{name: "599 code", err: errStatus599, expected: true},
		// Truncated/malformed downloaded Helm repository index (#5257).
		{
			name:     "truncated repo index (converting YAML to JSON)",
			err:      errTruncatedIndex,
			expected: true,
		},
		// Genuine invalid user values must NOT be retried (narrow-scope guard).
		{name: "invalid values yaml not retried", err: errInvalidValuesYAML, expected: false},
		// Truncated schema fetch surfacing as a bare io.EOF detail.
		{name: "bare EOF", err: errBareEOF, expected: true},
		{name: "kubeconform EOF detail", err: errKubeconformEOF, expected: true},
		{
			name:     "kubeconform EOF with attribution",
			err:      errKubeconformEOFAttributed,
			expected: true,
		},
		// Over-match guards: EOF in prose is not a transient fetch failure.
		{name: "prose mentioning EOF not retried", err: errProseEOF, expected: false},
		{name: "EOF-prefixed word not retried", err: errEOFPrefixed, expected: false},
		{
			name:     "prose EOF after a colon not retried",
			err:      errProseEOFAfterColon,
			expected: false,
		},
		// A joined multi-resource failure keeps the EOF retryable.
		{
			name:     "kubeconform EOF joined with a later failure",
			err:      errKubeconformEOFJoined,
			expected: true,
		},
	}
}

func TestIsRetryable(t *testing.T) {
	t.Parallel()

	for _, tt := range isRetryableCases() {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got := netretry.IsRetryable(tt.err)
			assert.Equal(t, tt.expected, got)
		})
	}
}

func TestExponentialDelay(t *testing.T) {
	t.Parallel()

	baseWait := 2 * time.Second
	maxWait := 15 * time.Second

	tests := []struct {
		name     string
		attempt  int
		expected time.Duration
	}{
		{name: "first attempt", attempt: 1, expected: 2 * time.Second},
		{name: "second attempt", attempt: 2, expected: 4 * time.Second},
		{name: "third attempt", attempt: 3, expected: 8 * time.Second},
		{name: "fourth attempt capped", attempt: 4, expected: 15 * time.Second},
		{name: "large attempt at max", attempt: 10, expected: 15 * time.Second},
		{name: "zero attempt same as first", attempt: 0, expected: 2 * time.Second},
		{name: "negative attempt same as first", attempt: -5, expected: 2 * time.Second},
		{name: "very large attempt capped at maxWait", attempt: 100, expected: 15 * time.Second},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got := netretry.ExponentialDelay(tt.attempt, baseWait, maxWait)
			assert.Equal(t, tt.expected, got)
		})
	}
}

// The number of an HTTP/2 stream is no HTTP status, although it can look like one.
func TestIsRetryable_IgnoresStreamNumbers(t *testing.T) {
	t.Parallel()

	assert.False(t, netretry.IsRetryable(errStreamNumber))
	assert.True(t, netretry.IsRetryable(errStreamNumberAndStatus))
	assert.False(t, netretry.IsRetryable(errLastStreamNumber))
	assert.True(t, netretry.IsRetryable(errLastStreamNumberAndStatus))
}
