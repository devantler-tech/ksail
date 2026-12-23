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
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/go-logr/logr"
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

var (
	errUnsupportedProtocol = errors.New("unsupported OTEL_EXPORTER_OTLP_PROTOCOL")
	errNotStarted          = errors.New("tracing could not start")
	errInvalidServer       = errors.New("not a usable address, so no traces are sent")
	errInvalidAttributes   = errors.New("OTEL_RESOURCE_ATTRIBUTES is not a list of name=value")
	errInvalidHeaders      = errors.New(
		"not a list of name=value, so the server may refuse the traces",
	)
)

// Command is the trace of one KSail command. A nil Command does nothing.
type Command struct {
	provider *sdktrace.TracerProvider
	span     trace.Span
	problems *problems
}

// Start begins a trace if the user named a server. The returned context carries it to the command.
//
// It sets no propagator: KSail's requests go to other people's servers, and must not carry trace headers.
func Start(ctx context.Context, version string) (context.Context, *Command) {
	var command *Command

	func() {
		// An invalid setting must not stop the command.
		defer func() {
			// What it recovers can quote a setting, so it is not printed.
			if recover() != nil {
				warn(errNotStarted)
			}
		}()

		command = start(ctx, version)
	}()

	if command == nil {
		return ctx, nil
	}

	return trace.ContextWithSpan(ctx, command.span), command
}

func start(ctx context.Context, version string) *Command {
	if !enabled() {
		return nil
	}

	// OpenTelemetry quotes an invalid setting in its own log, also when it holds a key.
	otel.SetLogger(logr.Discard())

	problems := new(problems)
	otel.SetErrorHandler(problems)
	checkHeaders()

	exporter, err := newExporter(ctx)
	if errors.Is(err, errUnsupportedProtocol) {
		warn(err)

		return nil
	}

	if err != nil {
		problems.Handle(err)

		return nil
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
		warn(errInvalidAttributes)
	}

	provider := sdktrace.NewTracerProvider(
		sdktrace.WithBatcher(redactor{exporter}),
		sdktrace.WithResource(attributes),
	)
	otel.SetTracerProvider(provider)

	//nolint:spancheck // Finish ends it.
	_, span := provider.Tracer(serviceName).Start(ctx, serviceName)

	//nolint:spancheck // Finish ends it.
	return &Command{provider: provider, span: span, problems: problems}
}

// Finish names the trace after the command that ran, ends it and sends what is left.
func (c *Command) Finish(executed *cobra.Command, failure error) {
	if c == nil {
		return
	}

	// Tracing must never change how a command ends.
	defer func() { _ = recover() }()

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
		c.problems.Handle(err)
	}
}

func enabled() bool {
	if strings.EqualFold(os.Getenv("OTEL_SDK_DISABLED"), "true") ||
		strings.EqualFold(os.Getenv("OTEL_TRACES_EXPORTER"), "none") {
		return false
	}

	for _, name := range []string{
		"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "OTEL_EXPORTER_OTLP_ENDPOINT",
	} {
		value := strings.TrimSpace(os.Getenv(name))
		if value == "" {
			continue
		}

		server, err := url.Parse(value)
		if err != nil || (protocol() != "grpc" && !isWebAddress(server)) {
			warn(fmt.Errorf("%s is %w", name, errInvalidServer))

			return false
		}

		return true
	}

	return false
}

// checkHeaders names a setting that holds an unreadable key. It never prints the value.
func checkHeaders() {
	for _, name := range []string{
		"OTEL_EXPORTER_OTLP_TRACES_HEADERS", "OTEL_EXPORTER_OTLP_HEADERS",
	} {
		for header := range strings.SplitSeq(os.Getenv(name), ",") {
			if strings.TrimSpace(header) != "" && !isReadable(header) {
				warn(fmt.Errorf("%s is %w", name, errInvalidHeaders))

				break
			}
		}
	}
}

// isReadable tells whether OpenTelemetry can use a header. It drops the others without a word.
func isReadable(header string) bool {
	name, value, found := strings.Cut(header, "=")
	_, err := url.PathUnescape(value)

	return found && err == nil && !strings.ContainsAny(strings.TrimSpace(name), " :")
}

// isWebAddress leaves out the sockets and name lookups that only gRPC can use.
func isWebAddress(server *url.URL) bool {
	return server.Host != "" && (server.Scheme == "http" || server.Scheme == "https")
}

func protocol() string {
	value := os.Getenv("OTEL_EXPORTER_OTLP_TRACES_PROTOCOL")
	if value == "" {
		value = os.Getenv("OTEL_EXPORTER_OTLP_PROTOCOL")
	}

	return value
}

func newExporter(ctx context.Context) (*otlptrace.Exporter, error) {
	var (
		exporter *otlptrace.Exporter
		err      error
	)

	switch protocol() {
	case "", "http/protobuf", "http/json":
		exporter, err = otlptracehttp.New(ctx, otlptracehttp.WithProxy(directProxy))
	case "grpc":
		exporter, err = otlptracegrpc.New(ctx)
	default:
		return nil, errUnsupportedProtocol
	}

	if err != nil {
		return nil, fmt.Errorf("create the trace exporter: %w", err)
	}

	return exporter, nil
}
