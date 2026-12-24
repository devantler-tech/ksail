//go:build tools

// Package tools lists what the release build instruments automatically. Build with `make build-instrumented`.
//
// go.opentelemetry.io/otelc-contrib/instrumentation/go.opentelemetry.io/otel/init is left out on purpose:
// it sends to localhost when no server is set, and records the command line. pkg/tracing replaces it.
package tools

import (
	_ "go.opentelemetry.io/otelc-contrib/instrumentation/go.opentelemetry.io/otel/sdk/trace/otelctrace"
	_ "go.opentelemetry.io/otelc-contrib/instrumentation/go.opentelemetry.io/otel/trace/otelctrace"
	_ "go.opentelemetry.io/otelc-contrib/instrumentation/google.golang.org/grpc/otelcgrpc/client"
	_ "go.opentelemetry.io/otelc-contrib/instrumentation/net/http/otelchttp/client"
)
