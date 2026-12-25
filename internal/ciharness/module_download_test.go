package ciharness_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type moduleDownloadScenario struct {
	name                               string
	failures, operationExit, downloads int
	operations                         int
	backoff                            string
}

// The desktop release must reach the guarded module download before compilation.
func TestDesktopReleaseUsesModuleDownloadSetup(t *testing.T) {
	t.Parallel()

	steps := readReleaseJobs(t)["desktop"].Steps
	setupIndex, buildIndex := -1, -1
	publishedSetup := ksailActionPin(t, "setup-desktop-build")

	for index, step := range steps {
		if step.Uses == "./.github/actions/setup-desktop-build" ||
			step.Uses == publishedSetup {
			setupIndex = index

			assert.Equal(t, "needs.validate-release-ref.outputs.release-mode == 'build'", step.If)
			assert.False(t, step.ContinueOnError)
		}

		if strings.Contains(step.Run, "go build") {
			buildIndex = index
		}
	}

	require.NotEqual(t, -1, setupIndex, "desktop release must use the download-protected setup")
	require.NotEqual(t, -1, buildIndex, "test must inspect the real desktop build entry point")
	assert.Less(t, setupIndex, buildIndex, "downloads must precede desktop compilation")
}

// Release builds and the shipped graph audit recover downloads without retrying their verdict.
func TestReleaseModuleDownloadRetries(t *testing.T) {
	t.Parallel()
	requireTestExecutable(t, "bash")

	jobs := readReleaseJobs(t)
	desktop := readCompositeAction(t, ".github/actions/setup-desktop-build/action.yml")

	targets := map[string][]harnessStep{
		"cli":              jobs["goreleaser"].Steps,
		"macos":            jobs["desktop-macos"].Steps,
		"desktop":          desktop.Runs.Steps,
		"dependency_audit": readCIWorkflow(t, ".github/workflows/ci.yaml").Jobs["release-graph-audit"].Steps,
	}
	for target, steps := range targets {
		t.Run(target, func(t *testing.T) {
			t.Parallel()

			prefetch := releaseModuleDownloadStep(t, steps)

			downstreamRun := moduleDownloadOperation(t, target, steps)
			for _, scenario := range []moduleDownloadScenario{
				{name: "cache_warm", downloads: 1, operations: 1},
				{name: "two_proxy_blips", failures: 2, downloads: 3, operations: 1, backoff: "5\n10\n"},
				{name: "exhausted", failures: 3, downloads: 3, backoff: "5\n10\n"},
				{name: "downstream_error", operationExit: 37, downloads: 1, operations: 1},
			} {
				t.Run(scenario.name, func(t *testing.T) {
					t.Parallel()
					runModuleDownloadScenario(
						t, prefetch, downstreamRun, ".github/actions/setup-desktop-build", scenario,
					)
				})
			}
		})
	}
}

// Select the real audit invocation or the existing synthetic release-build control.
func moduleDownloadOperation(t *testing.T, target string, steps []harnessStep) string {
	t.Helper()

	if target != "dependency_audit" {
		return "go build"
	}

	prefetch := findHarnessStep(t, steps, "📥 Download Go modules before the audit")
	require.Equal(t, "bash .github/scripts/download-go-modules.sh", strings.TrimSpace(prefetch.Run))

	auditSteps := 0

	for _, step := range steps {
		if step.Name == "🔐 Audit Shipped Dependency Graphs" {
			auditSteps++
		}
	}

	require.Equal(t, 1, auditSteps,
		"workflow must contain exactly one shipped dependency audit step")

	step := findHarnessStep(t, steps, "🔐 Audit Shipped Dependency Graphs")
	require.Equal(t, "go test ./pkg/client/kubescape/... -count=1", strings.TrimSpace(step.Run),
		"audit findings must not be retried or hidden by a shell wrapper")
	require.Empty(t, step.If)
	require.False(t, step.ContinueOnError)

	return step.Run
}

// Require a single unconditional prefetch between Go setup and the downstream operation.
func releaseModuleDownloadStep(t *testing.T, steps []harnessStep) harnessStep {
	t.Helper()

	var prefetch harnessStep

	prefetchIndex, setupIndex, buildIndex := -1, -1, len(steps)
	for index, step := range steps {
		if strings.HasPrefix(step.Uses, "actions/setup-go@") {
			setupIndex = index
		}

		if strings.Contains(step.Run, "download-go-modules.sh") {
			require.Equal(t, -1, prefetchIndex, "one bounded download phase per job")

			prefetch, prefetchIndex = step, index
		}

		if strings.HasPrefix(step.Uses, "goreleaser/goreleaser-action@") ||
			step.Name == "🔐 Audit Shipped Dependency Graphs" {
			buildIndex = index
		}
	}

	require.NotEqual(t, -1, prefetchIndex, "release job must prefetch modules before building")
	require.NotEqual(t, -1, setupIndex, "release job must configure Go before downloading")
	assert.Greater(t, prefetchIndex, setupIndex, "use the configured Go toolchain")
	assert.Less(t, prefetchIndex, buildIndex, "downloads must finish before GoReleaser")

	if buildIndex < len(steps) &&
		strings.HasPrefix(steps[buildIndex].Uses, "goreleaser/goreleaser-action@") {
		assert.Equal(t, "needs.validate-release-ref.outputs.release-mode == 'build'", prefetch.If)
	} else {
		assert.Empty(t, prefetch.If)
	}

	assert.False(t, prefetch.ContinueOnError)

	return prefetch
}

// Execute the checked-in downloader with recorded transport, backoff and downstream results.
// actionPath is the composite action directory a GITHUB_ACTION_PATH-relative step resolves from.
func runModuleDownloadScenario(
	t *testing.T,
	prefetch harnessStep,
	downstreamRun, actionPath string,
	scenario moduleDownloadScenario,
) {
	t.Helper()

	directory := t.TempDir()
	fixtures, err := os.OpenRoot(directory)
	require.NoError(t, err)

	t.Cleanup(func() { require.NoError(t, fixtures.Close()) })
	writeModuleDownloadStubs(t, directory)

	root, err := filepath.Abs(filepath.Join("..", ".."))
	require.NoError(t, err)

	command := exec.CommandContext(t.Context(), "bash", "-e", "-o", "pipefail")
	command.Stdin = strings.NewReader(prefetch.Run + "\n" + downstreamRun)
	command.Dir = root
	command.Env = append(os.Environ(),
		"PATH="+directory+string(os.PathListSeparator)+os.Getenv("PATH"),
		"GITHUB_ACTION_PATH="+filepath.Join(root, actionPath),
		"DOWNLOAD_CALLS="+filepath.Join(directory, "calls"),
		"DOWNLOAD_DELAYS="+filepath.Join(directory, "delays"),
		"DOWNLOAD_FAILURES="+strconv.Itoa(scenario.failures),
		"OPERATION_EXIT="+strconv.Itoa(scenario.operationExit))

	output, runErr := command.CombinedOutput()
	assertModuleDownloadResult(t, scenario, string(output), runErr)

	actual, err := fixtures.ReadFile("calls")
	require.NoError(t, err)
	assert.Equal(t, scenario.downloads, strings.Count(string(actual), "download\n"))
	assert.Equal(t, scenario.operations, strings.Count(string(actual), "operation\n"))

	if scenario.backoff != "" {
		actualDelays, readErr := fixtures.ReadFile("delays")
		require.NoError(t, readErr)
		assert.Equal(t, scenario.backoff, string(actualDelays))
	} else {
		assert.NoFileExists(
			t,
			filepath.Join(directory, "delays"),
			"successful downloads must not sleep",
		)
	}
}

// Distinguish exhausted downloads from the original downstream command's failure.
func assertModuleDownloadResult(
	t *testing.T,
	scenario moduleDownloadScenario,
	output string,
	err error,
) {
	t.Helper()

	if scenario.failures < 3 && scenario.operationExit == 0 {
		require.NoErrorf(t, err, "recovery failed: %s", output)

		return
	}

	var exitErr *exec.ExitError
	require.ErrorAs(t, err, &exitErr, "failure must propagate")

	if scenario.failures == 3 {
		assert.Equal(t, 1, exitErr.ExitCode())
		assert.Contains(t, output, "Go module download")
		assert.Contains(t, output, "3 attempts")
	} else {
		assert.Equal(
			t,
			scenario.operationExit,
			exitErr.ExitCode(),
			"retain the downstream command's actual failure",
		)
	}
}

// Replace network and sleep effects while retaining the production retry script's decisions.
func writeModuleDownloadStubs(t *testing.T, directory string) {
	t.Helper()
	writeExecutableStub(t, filepath.Join(directory, "go"), `#!/usr/bin/env bash
set -euo pipefail
# A pinned-release download must name its module; a bare graph download is then wrong.
if [[ -n "${PINNED_RELEASE:-}" && "$*" == "mod download" ]]; then
	printf 'pinned download lost its module: %s\n' "$*" >&2
	exit 64
fi
case "$*" in
"mod download"|"mod download example.invalid/provenance@v1.0.0"|"list -deps -test "*)
	count=0
	if [[ -f "$DOWNLOAD_CALLS" ]]; then count=$(wc -l < "$DOWNLOAD_CALLS"); fi
	printf 'download\n' >> "$DOWNLOAD_CALLS"
	[[ "$count" -ge "$DOWNLOAD_FAILURES" ]]
	;;
"build"|"test ./pkg/client/kubescape/... -count=1")
	printf 'operation\n' >> "$DOWNLOAD_CALLS"
	exit "$OPERATION_EXIT"
	;;
*) printf 'unexpected Go command: %s\n' "$*" >&2; exit 64 ;;
esac
`)
	writeExecutableStub(t, filepath.Join(directory, "sleep"), `#!/usr/bin/env bash
set -euo pipefail
printf '%s\n' "$*" >> "$DOWNLOAD_DELAYS"
`)
}

// The narrow Windows and macOS checks compile a few files on runners that have no shared module
// archive, so a full restore would download the whole graph on every run. Each one instead fetches
// only its own packages' modules through a bounded retry before it compiles (#8053): a dropped Go
// proxy stream is retried, while the check itself still runs once and fails on its own error.
func TestNarrowChecksDownloadPackageModulesThroughBoundedRetry(t *testing.T) {
	t.Parallel()
	requireTestExecutable(t, "bash")

	const script = ".github/scripts/download-go-package-modules.sh"

	jobs := readCIWorkflow(t, ".github/workflows/ci.yaml").Jobs
	for job, want := range map[string]struct {
		directory, operation string
		packages             []string
	}{
		"native-home-paths": {
			packages: []string{
				"./pkg/fsutil/path_test.go ./pkg/fsutil/containment_test.go ./pkg/fsutil/helpers_test.go",
				"./pkg/k8s/kubeconfig_merge_test.go",
			},
			operation: "🔎 Verify native home paths and symlink handling",
		},
		"windows-notice-staging": {
			packages:  []string{".github/scripts/go-notices.go"},
			operation: "🔎 Stage the Windows desktop notices",
		},
		"verify-bash-32-workflow-contract": {
			directory: "internal/ciharness",
			packages:  []string{"kubernetes_update_test.go system_test_harness_test.go"},
			operation: "🧪 Verify empty arguments under Bash 3.2",
		},
		"verify-go-archive": {
			packages:  []string{"./internal/moduleintegrity/cmd/verify"},
			operation: "🧪 Verify parity guard behavior",
		},
	} {
		t.Run(job, func(t *testing.T) {
			t.Parallel()

			steps := jobs[job].Steps
			download := findHarnessStep(t, steps, "📥 Download Go modules")

			path := script
			if want.directory != "" {
				path = "../../" + script
			}

			assertPackageDownloadCommands(t, download.Run, path, want.packages)
			assert.Equal(t, want.directory, download.WorkingDirectory)
			assert.Empty(t, download.If, "every run must download through the retry")
			assert.False(t, download.ContinueOnError, "an exhausted download must fail the job")
			assert.Less(t, harnessStepIndex(t, steps, "⚙️ Setup Go"),
				harnessStepIndex(t, steps, download.Name), "download with the configured toolchain")
			assert.Less(t, harnessStepIndex(t, steps, download.Name),
				harnessStepIndex(t, steps, want.operation), "download before the check compiles")
		})
	}
}

// The desktop checks on Linux, Windows and macOS survive a dropped Go proxy stream (#8053).
func TestDesktopChecksDownloadThroughBoundedRetry(t *testing.T) {
	t.Parallel()

	jobs := readCIWorkflow(t, ".github/workflows/desktop.yaml").Jobs
	for job, want := range map[string]struct{ download, script, compile string }{
		"build-desktop": {
			download: "🧹 Verify shared module is tidy",
			script:   "bash .github/scripts/verify-go-tidy.sh",
			compile:  "🏗️ Build desktop app",
		},
		"build-macos": {
			download: "📥 Download Go modules",
			script:   "bash .github/scripts/download-go-modules.sh",
			compile:  "🧪 Test desktop app (Darwin helpers included)",
		},
	} {
		t.Run(job, func(t *testing.T) {
			t.Parallel()

			steps := jobs[job].Steps
			download := findHarnessStep(t, steps, want.download)

			assert.Equal(t, want.script, strings.TrimSpace(download.Run))
			assert.Empty(t, download.If, "every run must download through the retry")
			assert.False(t, download.ContinueOnError, "an exhausted download must fail the job")
			assert.Less(t, harnessStepIndex(t, steps, "⚙️ Setup Go"),
				harnessStepIndex(t, steps, want.download), "download with the configured toolchain")
			assert.Less(t, harnessStepIndex(t, steps, want.download),
				harnessStepIndex(t, steps, want.compile), "download before the first compilation")
		})
	}
}

// goTidyScenario is one run of the tidy check with a number of lost downloads.
type goTidyScenario struct {
	lost, calls, exit      int
	diff, message, backoff string
}

// A tidy check without an answer is tried again; an untidy module fails on the first answer.
func TestGoTidyCheckRetriesOnlyWithoutAnAnswer(t *testing.T) {
	t.Parallel()
	requireTestExecutable(t, "bash")

	const (
		closed = "the remote host closed the connection"
		untidy = "+require example.invalid"
	)

	for name, scenario := range map[string]goTidyScenario{
		"tidy":      {calls: 1},
		"two_lost":  {lost: 2, calls: 3, message: closed, backoff: "5\n10\n"},
		"exhausted": {lost: 3, calls: 3, exit: 7, message: closed, backoff: "5\n10\n"},
		"untidy":    {calls: 1, exit: 1, diff: untidy, message: "is not tidy"},
		"untidy_after_one": {
			lost: 1, calls: 2, exit: 1, diff: untidy, message: "is not tidy", backoff: "5\n",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			runGoTidyScenario(t, scenario)
		})
	}
}

// Run the checked-in script against a stub whose lost downloads exit 7 without a diff.
func runGoTidyScenario(t *testing.T, scenario goTidyScenario) {
	t.Helper()

	directory := t.TempDir()
	writeModuleDownloadStubs(t, directory)
	writeExecutableStub(t, filepath.Join(directory, "go"), `#!/usr/bin/env bash
set -euo pipefail
[[ "$*" == "mod tidy -diff" ]] || exit 64
printf 'tidy\n' >> "$DOWNLOAD_CALLS"
if [[ "$(wc -l < "$DOWNLOAD_CALLS")" -le "$DOWNLOAD_FAILURES" ]]; then
	echo 'go: the remote host closed the connection' >&2
	exit 7
fi
if [[ -n "$TIDY_DIFF" ]]; then printf '%s\n' "$TIDY_DIFF"; exit 1; fi
`)

	calls, delays := filepath.Join(directory, "calls"), filepath.Join(directory, "delays")
	require.NoError(t, os.WriteFile(delays, nil, 0o600))

	command := exec.CommandContext(t.Context(), "bash", ".github/scripts/verify-go-tidy.sh")
	command.Dir = filepath.Join("..", "..")

	command.Env = append(os.Environ(),
		"PATH="+directory+string(os.PathListSeparator)+os.Getenv("PATH"),
		"DOWNLOAD_CALLS="+calls,
		"DOWNLOAD_DELAYS="+delays,
		"DOWNLOAD_FAILURES="+strconv.Itoa(scenario.lost),
		"TIDY_DIFF="+scenario.diff)

	output, runErr := command.CombinedOutput()
	if scenario.exit == 0 {
		require.NoErrorf(t, runErr, "check failed: %s", output)
	} else {
		var exitErr *exec.ExitError
		require.ErrorAs(t, runErr, &exitErr)
		assert.Equal(t, scenario.exit, exitErr.ExitCode())
	}

	assert.Contains(t, string(output), scenario.message)
	assert.Contains(t, string(output), scenario.diff, "show what is not tidy")

	recorded, err := os.ReadFile(calls) //nolint:gosec // The test created this path.
	require.NoError(t, err)
	assert.Equal(t, scenario.calls, strings.Count(string(recorded), "tidy\n"))

	waited, err := os.ReadFile(delays) //nolint:gosec // The test created this path.
	require.NoError(t, err)
	assert.Equal(t, scenario.backoff, string(waited))
}

func assertPackageDownloadCommands(t *testing.T, run, script string, groups []string) {
	t.Helper()

	body := strings.ReplaceAll(run, "\\\n", " ")
	commands := strings.Split(strings.TrimSpace(body), "\n")
	require.Len(t, commands, len(groups), "run one bounded download per file group")

	for i, packages := range groups {
		want := "bash " + script + " " + packages
		got := strings.Join(strings.Fields(commands[i]), " ")
		assert.Equal(t, want, got, "download exactly the packages the check compiles")
	}
}

// The narrow download retries a dropped Go proxy stream, gives up after three attempts with its
// own error, and leaves a later build failure as the job's real verdict (#8053).
func TestPackageModuleDownloadRetries(t *testing.T) {
	t.Parallel()
	requireTestExecutable(t, "bash")

	prefetch := harnessStep{
		Run: "bash .github/scripts/download-go-package-modules.sh ./pkg/fsutil/path_test.go",
	}
	for _, scenario := range []moduleDownloadScenario{
		{name: "cache_warm", downloads: 1, operations: 1},
		{name: "two_proxy_blips", failures: 2, downloads: 3, operations: 1, backoff: "5\n10\n"},
		{name: "exhausted", failures: 3, downloads: 3, backoff: "5\n10\n"},
		{name: "downstream_error", operationExit: 37, downloads: 1, operations: 1},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			t.Parallel()
			runModuleDownloadScenario(
				t,
				prefetch,
				"go build",
				".github/actions/restore-go-modules",
				scenario,
			)
		})
	}
}

// The provenance checks fetch the exact upstream release they compare a local replacement
// against. Naming that release must still go through the bounded retry, give up after three
// attempts with its own error, and leave the check's own failure as the job's verdict (#8053).
func TestPinnedModuleVersionDownloadRetries(t *testing.T) {
	t.Parallel()
	requireTestExecutable(t, "bash")

	prefetch := harnessStep{
		Run: "PINNED_RELEASE=1 bash .github/scripts/download-go-module-versions.sh example.invalid/provenance@v1.0.0",
	}
	for _, scenario := range []moduleDownloadScenario{
		{name: "cache_warm", downloads: 1, operations: 1},
		{name: "two_proxy_blips", failures: 2, downloads: 3, operations: 1, backoff: "5\n10\n"},
		{name: "exhausted", failures: 3, downloads: 3, backoff: "5\n10\n"},
		{name: "downstream_error", operationExit: 37, downloads: 1, operations: 1},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			t.Parallel()
			runModuleDownloadScenario(
				t,
				prefetch,
				"go build",
				".github/actions/restore-go-modules",
				scenario,
			)
		})
	}
}

// Each provenance check fetches its own pinned upstream release through the bounded retry
// before reading it, so the pin lives in one place and a dropped proxy stream is retried.
func TestProvenanceChecksFetchPinnedReleasesThroughRetry(t *testing.T) {
	t.Parallel()

	for _, script := range []string{
		".github/scripts/verify-go-archive-parity.sh",
		".github/scripts/verify-otelzap-parity.sh",
	} {
		t.Run(filepath.Base(script), func(t *testing.T) {
			t.Parallel()

			text := string(readRepoFile(t, script))
			retry := strings.Index(text,
				`bash "${script_dir}/download-go-module-versions.sh" "${module}@${version}"`)
			read := strings.Index(text, `go mod download -json "${module}@${version}"`)

			require.NotEqual(t, -1, retry, "the pinned release must be fetched through the retry")
			require.NotEqual(t, -1, read, "test must inspect the real metadata read")
			assert.Less(t, retry, read, "fetch through the retry before reading the metadata")
		})
	}
}
