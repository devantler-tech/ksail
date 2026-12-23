package tracing

import (
	"context"
	"fmt"
	"net/url"
	"strings"

	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

// redactor removes what can hold a secret before spans leave the machine. The automatic instrumentation
// records the text of errors and whole addresses, and KSail's requests carry selectors, commands and
// tokens in the query of an address.
type redactor struct {
	sdktrace.SpanExporter
}

// ExportSpans sends the spans without those parts.
func (r redactor) ExportSpans(ctx context.Context, spans []sdktrace.ReadOnlySpan) error {
	redacted := make([]sdktrace.ReadOnlySpan, 0, len(spans))
	for _, span := range spans {
		redacted = append(redacted, redactedSpan{span})
	}

	err := r.SpanExporter.ExportSpans(ctx, redacted)
	if err != nil {
		return fmt.Errorf("export spans: %w", err)
	}

	return nil
}

type redactedSpan struct {
	sdktrace.ReadOnlySpan
}

// Status keeps the code and leaves out the text, which quotes the error.
func (s redactedSpan) Status() sdktrace.Status {
	return sdktrace.Status{Code: s.ReadOnlySpan.Status().Code}
}

// Events is empty: the instrumentation uses events only for the text of errors.
func (s redactedSpan) Events() []sdktrace.Event {
	return nil
}

// Attributes shortens every address to its host and path.
func (s redactedSpan) Attributes() []attribute.KeyValue {
	original := s.ReadOnlySpan.Attributes()
	attributes := make([]attribute.KeyValue, 0, len(original))

	for _, item := range original {
		if item.Key == "url.query" {
			continue
		}

		value := item.Value.AsString()
		if item.Value.Type() == attribute.STRING && strings.Contains(value, "://") {
			item.Value = attribute.StringValue(hostAndPath(value))
		}

		attributes = append(attributes, item)
	}

	return attributes
}

func hostAndPath(address string) string {
	parsed, err := url.Parse(address)
	if err != nil {
		return "unreadable address"
	}

	return (&url.URL{Scheme: parsed.Scheme, Host: parsed.Host, Path: parsed.Path}).String()
}
