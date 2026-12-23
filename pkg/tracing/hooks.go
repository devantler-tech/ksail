package tracing

import (
	// The release build links these hooks into every binary. Importing them here puts them in KSail's normal
	// dependency graph too, so the licence notices and the vulnerability checks cover what is shipped.
	_ "go.opentelemetry.io/otelc-contrib/instrumentation/go.opentelemetry.io/otel/sdk/trace/otelctrace"
	_ "go.opentelemetry.io/otelc-contrib/instrumentation/go.opentelemetry.io/otel/trace/otelctrace"
	_ "go.opentelemetry.io/otelc-contrib/instrumentation/google.golang.org/grpc/otelcgrpc/client"
	_ "go.opentelemetry.io/otelc-contrib/instrumentation/net/http/otelchttp/client"
)
