#!/usr/bin/env bash
# Runs a go command with OpenTelemetry's compile-time instrumentation (see otel.instrumentation.go).
# GoReleaser uses it in place of go: scripts/go-instrumented.sh build -o ksail .
#
# With KSAIL_PREBUILT_DIR set, a build takes the program that another job of the same release built
# with this script, and refuses one for another commit or platform. A build takes nine minutes and
# the tool runs one at a time on a machine, so the release builds each platform on its own machine.
set -euo pipefail

prebuilt="${KSAIL_PREBUILT_DIR:-}"

# The instrumentation tool runs on this machine, also when the build is for another platform.
if [[ -z "$prebuilt" || "${1:-}" != build ]]; then
	otelc="$(env -u GOOS -u GOARCH -u GOFLAGS go tool -n go.opentelemetry.io/otelc/tool/cmd/otelc)"
	"$otelc" go "$@"
fi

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
if [[ -n "$prebuilt" ]]; then
	: "${GOOS:?Set GOOS to choose the prebuilt program}" "${GOARCH:?Set GOARCH to choose the prebuilt program}"
	install -m 0755 "$prebuilt/ksail-$GOOS-$GOARCH" "$binary"
	settings="$(env -u GOOS -u GOARCH go version -m "$binary")"
	for setting in "GOOS=$GOOS" "GOARCH=$GOARCH" "vcs.revision=$(git rev-parse HEAD)"; do
		if ! grep -qxF $'\tbuild\t'"$setting" <<<"$settings"; then
			echo "The prebuilt program for $GOOS/$GOARCH was not built with $setting." >&2
			exit 1
		fi
	done
fi
for hook in otelchttp/client.BeforeRoundTrip otelcgrpc/client.BeforeNewClient; do
	if ! LC_ALL=C grep -aqF "$hook" "$binary"; then
		echo "The build does not contain the hook $hook, so it would record no calls." >&2
		exit 1
	fi
done
