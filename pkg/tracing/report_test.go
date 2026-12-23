package tracing_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/devantler-tech/ksail/v7/pkg/tracing"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
)

// printed traces a command and returns what KSail wrote to the error output.
func printed(t *testing.T) string {
	t.Helper()

	return printedDuring(t, func(context.Context) {})
}

func printedDuring(t *testing.T, work func(context.Context)) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "stderr")
	file, err := os.Create(path) //nolint:gosec // In the test's own folder.
	require.NoError(t, err)

	original := os.Stderr
	os.Stderr = file

	t.Cleanup(func() { os.Stderr = original })

	ctx, traced := tracing.Start(context.Background(), "1.2.3")
	require.NotNil(t, traced)
	work(ctx)
	traced.Finish(command(), nil)

	os.Stderr = original

	require.NoError(t, file.Close())

	output, err := os.ReadFile(path) //nolint:gosec // In the test's own folder.
	require.NoError(t, err)

	return string(output)
}

func TestTheAnswerOfTheServerIsNotPrinted(t *testing.T) {
	clearEnvironment(t)

	refusing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "unknown key "+r.Header.Get("X-Api-Key"), http.StatusUnauthorized)
	}))
	t.Cleanup(refusing.Close)
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", refusing.URL)
	t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", "x-api-key="+secret)

	output := printed(t)
	assert.NotContains(t, output, secret)
	assert.Contains(t, output, "the server answered 401")
}

func TestARedirectDoesNotTakeTheTracesElsewhere(t *testing.T) {
	clearEnvironment(t)

	var elsewhere atomic.Int32

	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		elsewhere.Add(1)
	}))
	t.Cleanup(other.Close)

	named := httptest.NewServer(http.RedirectHandler(other.URL, http.StatusTemporaryRedirect))
	t.Cleanup(named.Close)
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", named.URL)
	t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", "x-api-key="+secret)

	output := printed(t)
	assert.Zero(t, elsewhere.Load())
	assert.Contains(t, output, "which KSail refuses")
}

func TestJSONIsAccepted(t *testing.T) {
	clearEnvironment(t)

	url, bodies := server(t)
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", url)
	t.Setenv("OTEL_EXPORTER_OTLP_PROTOCOL", "http/json")

	assert.Empty(t, printed(t))
	assert.Contains(t, string(<-bodies), `"resourceSpans"`)
}

// A long command sends its traces every few seconds, and must not repeat the same problem each time.
func TestAProblemIsPrintedOncePerCommand(t *testing.T) {
	clearEnvironment(t)

	var attempts atomic.Int32

	refusing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		attempts.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(refusing.Close)
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", refusing.URL)
	t.Setenv("OTEL_BSP_SCHEDULE_DELAY", "1")

	for range 2 {
		attempts.Store(0)

		output := printedDuring(t, func(ctx context.Context) {
			for want := range int32(3) {
				_, span := otel.Tracer("test").Start(ctx, "call")
				span.End()
				require.Eventually(t, func() bool { return attempts.Load() > want },
					10*time.Second, time.Millisecond)
			}
		})
		assert.Equal(t, 1, strings.Count(output, "the server answered 401"), output)
	}
}
