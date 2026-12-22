#!/usr/bin/env bash
# Runs a go command with OpenTelemetry's compile-time instrumentation (see otel.instrumentation.go).
# GoReleaser uses it in place of go: scripts/go-instrumented.sh build -o ksail .
set -euo pipefail

# The instrumentation tool runs on this machine, also when the build is for another platform.
otelc="$(env -u GOOS -u GOARCH -u GOFLAGS go tool -n go.opentelemetry.io/otelc/tool/cmd/otelc)"

exec "$otelc" go "$@"
