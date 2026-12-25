package tracing_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/devantler-tech/ksail/v7/pkg/tracing"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
	collector "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"
)

const secret = "hunter2"

var errCommand = errors.New("cannot log in with " + secret)

// server records the bodies it receives.
func server(t *testing.T) (string, <-chan []byte) {
	t.Helper()

	bodies := make(chan []byte, 10)
	handler := func(_ http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		bodies <- body
	}
	listener := httptest.NewServer(http.HandlerFunc(handler))
	t.Cleanup(listener.Close)

	return listener.URL, bodies
}

// clearEnvironment removes the settings of the machine that runs the tests.
func clearEnvironment(t *testing.T) {
	t.Helper()

	for _, name := range []string{
		"OTEL_SDK_DISABLED", "OTEL_TRACES_EXPORTER", "OTEL_EXPORTER_OTLP_ENDPOINT",
		"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "OTEL_EXPORTER_OTLP_PROTOCOL",
		"OTEL_EXPORTER_OTLP_TRACES_PROTOCOL", "OTEL_TRACES_SAMPLER", "OTEL_RESOURCE_ATTRIBUTES",
		"OTEL_SERVICE_NAME", "OTEL_EXPORTER_OTLP_HEADERS", "OTEL_EXPORTER_OTLP_TRACES_HEADERS",
		"OTEL_BSP_MAX_QUEUE_SIZE",
	} {
		t.Setenv(name, "")
	}
}

func command() *cobra.Command {
	root := &cobra.Command{Use: "ksail"}
	child := &cobra.Command{Use: "create"}
	root.AddCommand(child)

	return child
}

func TestACommandIsTraced(t *testing.T) {
	clearEnvironment(t)

	url, bodies := server(t)
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", url)

	ctx, traced := tracing.Start(context.Background(), "1.2.3")
	_, call := otel.Tracer("test").Start(ctx, "GET", trace.WithAttributes(
		// What the automatic instrumentation records for a failed request.
		attribute.String(
			"url.full",
			"https://"+secret+":"+secret+"@api.example/pods?labelSelector="+secret+"#"+secret,
		),
		attribute.String("url.query", secret),
		attribute.Int("http.response.status_code", http.StatusTeapot),
	))
	call.RecordError(errCommand)
	call.SetStatus(codes.Error, errCommand.Error())
	call.End()
	traced.Finish(command(), errCommand)

	body := <-bodies
	assert.NotContains(t, string(body), secret)

	var request collector.ExportTraceServiceRequest

	require.NoError(t, proto.Unmarshal(body, &request))
	require.Len(t, request.GetResourceSpans(), 1)

	attributes := map[string]string{}
	for _, item := range request.GetResourceSpans()[0].GetResource().GetAttributes() {
		attributes[item.GetKey()] = item.GetValue().GetStringValue()
	}

	assert.Equal(t, "ksail", attributes["service.name"])
	assert.Equal(t, "1.2.3", attributes["service.version"])

	for _, private := range []string{"process.command_args", "process.owner", "host.name"} {
		assert.NotContains(t, attributes, private)
	}

	parents := map[string][]byte{}
	identifiers := map[string][]byte{}
	called := map[string]string{}

	for _, scope := range request.GetResourceSpans()[0].GetScopeSpans() {
		for _, span := range scope.GetSpans() {
			parents[span.GetName()] = span.GetParentSpanId()
			identifiers[span.GetName()] = span.GetSpanId()

			for _, item := range span.GetAttributes() {
				called[item.GetKey()] = item.GetValue().String()
			}

			assert.Equal(t, tracepb.Status_STATUS_CODE_ERROR, span.GetStatus().GetCode())
		}
	}

	require.Contains(t, identifiers, "ksail create")
	assert.Equal(t, identifiers["ksail create"], parents["GET"])
	assert.Contains(t, called["url.full"], "https://api.example/pods")
	assert.Contains(t, called["http.response.status_code"], "418")
}

func TestNothingIsSentUnlessAServerIsNamed(t *testing.T) {
	url, bodies := server(t)

	for name, environment := range map[string]map[string]string{
		"no server": {},
		"SDK off":   {"OTEL_EXPORTER_OTLP_ENDPOINT": url, "OTEL_SDK_DISABLED": "TRUE"},
		"traces off": {
			"OTEL_EXPORTER_OTLP_ENDPOINT": url, "OTEL_TRACES_EXPORTER": "none",
		},
		"blank server":  {"OTEL_EXPORTER_OTLP_ENDPOINT": " "},
		"broken server": {"OTEL_EXPORTER_OTLP_ENDPOINT": "http://me:" + secret + "@[bad"},

		"unknown protocol": {
			"OTEL_EXPORTER_OTLP_ENDPOINT": url, "OTEL_EXPORTER_OTLP_PROTOCOL": "carrier-pigeon",
		},
	} {
		t.Run(name, func(t *testing.T) {
			clearEnvironment(t)

			for key, value := range environment {
				t.Setenv(key, value)
			}

			_, traced := tracing.Start(context.Background(), "1.2.3")
			assert.Nil(t, traced)
			traced.Finish(command(), nil)
			assert.Empty(t, bodies)
		})
	}
}

// OpenTelemetry uses its default for a negative queue size, so the named server still gets traces.
func TestAnInvalidQueueSizeKeepsTracing(t *testing.T) {
	clearEnvironment(t)

	url, bodies := server(t)
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", url)
	t.Setenv("OTEL_BSP_MAX_QUEUE_SIZE", "-1")

	_, traced := tracing.Start(context.Background(), "1.2.3")
	require.NotNil(t, traced)
	traced.Finish(command(), nil)
	assert.NotEmpty(t, <-bodies)
}

func TestAHangingServerCannotHoldUpACommand(t *testing.T) {
	clearEnvironment(t)

	hanging := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		// Only a server that has read the request notices that the client left.
		_, _ = io.Copy(io.Discard, r.Body)

		<-r.Context().Done()
	}))

	t.Cleanup(func() {
		hanging.CloseClientConnections()
		hanging.Close()
	})
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", hanging.URL)

	_, traced := tracing.Start(context.Background(), "1.2.3")

	require.NotNil(t, traced)

	start := time.Now()

	traced.Finish(command(), nil)
	assert.Less(t, time.Since(start), 3*time.Second)
}

func TestRequestsCarryNoTraceHeaders(t *testing.T) {
	clearEnvironment(t)

	url, _ := server(t)
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", url)

	ctx, traced := tracing.Start(context.Background(), "1.2.3")

	require.NotNil(t, traced)

	headers := propagation.HeaderCarrier{}
	otel.GetTextMapPropagator().Inject(ctx, headers)
	traced.Finish(command(), nil)

	assert.Empty(t, headers)
}

// TestAnInvalidKeyIsNeverPrinted uses a separate process, because OpenTelemetry's log is global.
func TestAnInvalidKeyIsNeverPrinted(t *testing.T) {
	if os.Getenv("KSAIL_TEST_INVALID_KEY") != "" {
		_, traced := tracing.Start(context.Background(), "1.2.3")
		traced.Finish(command(), nil)

		return
	}

	clearEnvironment(t)

	url, _ := server(t)
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", url)
	t.Setenv("KSAIL_TEST_INVALID_KEY", "1")

	for name, header := range map[string]string{
		"colon":       "Authorization: Bearer " + secret,
		"padded key":  "Authorization: Basic " + secret + "==",
		"escape":      "authorization=%zz" + secret,
		"second item": "a=b," + secret,
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", header)

			output := runAgain(t)
			assert.NotContains(t, output, secret)
			assert.Contains(t, output, "OTEL_EXPORTER_OTLP_HEADERS")
		})
	}

	t.Run("valid", func(t *testing.T) {
		t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", "authorization=Bearer%20"+secret+", x-team=a==")
		assert.NotContains(t, runAgain(t), "OTEL_")
	})
}

func runAgain(t *testing.T) string {
	t.Helper()

	//nolint:gosec // This test's own program.
	output, err := exec.CommandContext(
		t.Context(), os.Args[0], "-test.run=^TestAnInvalidKeyIsNeverPrinted$",
	).CombinedOutput()
	require.NoError(t, err)

	return string(output)
}

func TestGRPCAcceptsASocket(t *testing.T) {
	clearEnvironment(t)
	t.Setenv("OTEL_EXPORTER_OTLP_PROTOCOL", "grpc")
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "unix:///nowhere.sock")

	_, traced := tracing.Start(context.Background(), "1.2.3")
	require.NotNil(t, traced)
	traced.Finish(command(), nil)
}
