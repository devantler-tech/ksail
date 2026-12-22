package tracing_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/devantler-tech/ksail/v7/pkg/tracing"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	collector "go.opentelemetry.io/proto/otlp/collector/trace/v1"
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
		"OTEL_SERVICE_NAME",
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
	_, call := otel.Tracer("test").Start(ctx, "GET")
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

	for _, scope := range request.GetResourceSpans()[0].GetScopeSpans() {
		for _, span := range scope.GetSpans() {
			parents[span.GetName()] = span.GetParentSpanId()
			identifiers[span.GetName()] = span.GetSpanId()
		}
	}

	require.Contains(t, identifiers, "ksail create")
	assert.Equal(t, identifiers["ksail create"], parents["GET"])
}

func TestNothingIsSentUnlessAServerIsNamed(t *testing.T) {
	url, bodies := server(t)

	for name, environment := range map[string]map[string]string{
		"no server": {},
		"SDK off":   {"OTEL_EXPORTER_OTLP_ENDPOINT": url, "OTEL_SDK_DISABLED": "TRUE"},
		"traces off": {
			"OTEL_EXPORTER_OTLP_ENDPOINT": url, "OTEL_TRACES_EXPORTER": "none",
		},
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

func TestAHangingServerCannotHoldUpACommand(t *testing.T) {
	clearEnvironment(t)

	hanging := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		// Only a server that has read the request notices that the client left.
		_, _ = io.Copy(io.Discard, r.Body)

		<-r.Context().Done()
	}))
	t.Cleanup(hanging.Close)
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", hanging.URL)

	_, traced := tracing.Start(context.Background(), "1.2.3")
	start := time.Now()

	traced.Finish(command(), nil)
	assert.Less(t, time.Since(start), 3*time.Second)
}

func TestRequestsCarryNoTraceHeaders(t *testing.T) {
	clearEnvironment(t)

	url, _ := server(t)
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", url)

	ctx, traced := tracing.Start(context.Background(), "1.2.3")
	headers := propagation.HeaderCarrier{}
	otel.GetTextMapPropagator().Inject(ctx, headers)
	traced.Finish(command(), nil)

	assert.Empty(t, headers)
}
