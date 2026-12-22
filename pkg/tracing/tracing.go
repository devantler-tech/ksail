// Package tracing sends traces of KSail's own work to the user's OpenTelemetry server.
//
// Release builds are instrumented at compile time (see otel.instrumentation.go), so every HTTP and gRPC
// call becomes a span without code in KSail. Nothing is sent until the user names a server in the standard
// OTEL_EXPORTER_OTLP_ENDPOINT or OTEL_EXPORTER_OTLP_TRACES_ENDPOINT variable. Traces hold addresses and
// resource names, so they go to that server only. The anonymous counts in pkg/telemetry are separate.
package tracing

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

const (
	serviceName = "ksail"

	// flushTimeout is the longest that an unreachable server may hold up the end of a command.
	flushTimeout = 2 * time.Second
)

var errUnsupportedProtocol = errors.New("unsupported OTEL_EXPORTER_OTLP_PROTOCOL")

// Command is the trace of one KSail command. A nil Command does nothing.
type Command struct {
	provider *sdktrace.TracerProvider
	span     trace.Span
}

// Start begins a trace if the user named a server. The returned context carries it to the command.
//
// It sets no propagator: KSail's requests go to other people's servers, and must not carry trace headers.
func Start(ctx context.Context, version string) (context.Context, *Command) {
	if !enabled() {
		return ctx, nil
	}

	exporter, err := newExporter(ctx)
	if err != nil {
		otel.Handle(err)

		return ctx, nil
	}

	// The command line and the user's name stay out: arguments can hold secrets.
	attributes, err := resource.New(
		ctx,
		resource.WithTelemetrySDK(),
		resource.WithOSType(),
		resource.WithAttributes(
			attribute.String("service.name", serviceName),
			attribute.String("service.version", version),
		),
		resource.WithFromEnv(),
	)
	if err != nil {
		otel.Handle(err)
	}

	provider := sdktrace.NewTracerProvider(
		sdktrace.WithBatcher(exporter),
		sdktrace.WithResource(attributes),
	)
	otel.SetTracerProvider(provider)

	//nolint:spancheck // Finish ends it.
	ctx, span := provider.Tracer(serviceName).Start(ctx, serviceName)

	return ctx, &Command{provider: provider, span: span} //nolint:spancheck // Finish ends it.
}

// Finish names the trace after the command that ran, ends it and sends what is left.
func (c *Command) Finish(executed *cobra.Command, failure error) {
	if c == nil {
		return
	}

	if executed != nil {
		c.span.SetName(executed.CommandPath())
	}

	if failure != nil {
		// The message stays out: it can quote a secret.
		c.span.SetStatus(codes.Error, "command failed")
	}

	c.span.End()

	ctx, cancel := context.WithTimeout(context.Background(), flushTimeout)
	defer cancel()

	err := c.provider.Shutdown(ctx)
	if err != nil {
		otel.Handle(fmt.Errorf("send traces: %w", err))
	}
}

func enabled() bool {
	if strings.EqualFold(os.Getenv("OTEL_SDK_DISABLED"), "true") ||
		strings.EqualFold(os.Getenv("OTEL_TRACES_EXPORTER"), "none") {
		return false
	}

	return os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT") != "" ||
		os.Getenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT") != ""
}

func newExporter(ctx context.Context) (*otlptrace.Exporter, error) {
	protocol := os.Getenv("OTEL_EXPORTER_OTLP_TRACES_PROTOCOL")
	if protocol == "" {
		protocol = os.Getenv("OTEL_EXPORTER_OTLP_PROTOCOL")
	}

	var (
		exporter *otlptrace.Exporter
		err      error
	)

	switch protocol {
	case "", "http/protobuf":
		exporter, err = otlptracehttp.New(ctx)
	case "grpc":
		exporter, err = otlptracegrpc.New(ctx)
	default:
		return nil, fmt.Errorf("%w: %q", errUnsupportedProtocol, protocol)
	}

	if err != nil {
		return nil, fmt.Errorf("create the trace exporter: %w", err)
	}

	return exporter, nil
}
