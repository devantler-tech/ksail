#!/usr/bin/env bash
# Run after npm run compile and npm run compile-tests. Supply a test extensions
# directory containing Kubernetes Tools, and a display (xvfb-run is sufficient).
set -euo pipefail
cd "$(dirname "$0")/../.."
: "${KSAIL_TEST_EXTENSIONS:?Set KSAIL_TEST_EXTENSIONS to an isolated extensions directory}"
export KSAIL_TEST_ROOT
KSAIL_TEST_ROOT=$(mktemp -d)
trap 'rm -rf -- "$KSAIL_TEST_ROOT"' EXIT
mkdir "$KSAIL_TEST_ROOT/empty"
mkdir -p "$KSAIL_TEST_ROOT/profile/User"
printf '{"ksail.binaryPath":"%s/missing","telemetry.telemetryLevel":"off","extensions.autoUpdate":false}' \
	"$KSAIL_TEST_ROOT" >"$KSAIL_TEST_ROOT/profile/User/settings.json"
export KUBECONFIG="$KSAIL_TEST_ROOT/kubeconfig"
timeout 90 "${CODE_BIN:-code}" --user-data-dir="$KSAIL_TEST_ROOT/profile" \
	--extensions-dir="$KSAIL_TEST_EXTENSIONS" --disable-telemetry --disable-updates \
	--disable-workspace-trust --skip-welcome --skip-release-notes \
	--extensionDevelopmentPath="$PWD" --extensionTestsPath="$PWD/out/test/firstCluster.vscode.js" \
	"$KSAIL_TEST_ROOT/empty"
