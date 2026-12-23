#!/usr/bin/env bash
# Runs a go command with OpenTelemetry's compile-time instrumentation (see otel.instrumentation.go).
# GoReleaser uses it in place of go: scripts/go-instrumented.sh build -o ksail .
set -euo pipefail

# The instrumentation tool runs on this machine, also when the build is for another platform.
otelc="$(env -u GOOS -u GOARCH -u GOFLAGS go tool -n go.opentelemetry.io/otelc/tool/cmd/otelc)"

"$otelc" go "$@"

[[ "${1:-}" == build ]] || exit 0

# The tool only warns when an update of Go or a library moved a function that it hooks into.
binary=''
previous=''
for argument in "$@"; do
	case "$argument" in
	-o=*) binary="${argument#-o=}" ;;
	*) [[ "$previous" != -o ]] || binary="$argument" ;;
	esac
	previous="$argument"
done
if [[ -z "$binary" || -d "$binary" ]]; then
	echo "Name the output file with -o, so the build can be checked." >&2
	exit 1
fi
for hook in otelchttp/client.BeforeRoundTrip otelcgrpc/client.BeforeNewClient; do
	if ! LC_ALL=C grep -aqF "$hook" "$binary"; then
		echo "The build does not contain the hook $hook, so it would record no calls." >&2
		exit 1
	fi
done
