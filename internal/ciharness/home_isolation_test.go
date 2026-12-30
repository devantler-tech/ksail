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

type homeGuardCase struct {
	name, mutation, diagnostic string
	failureClass               string
	exitCode                   int
	wantFailure                bool
}

const (
	homeGuardFirstShard = "test\n-count=1\n-json\n" +
		"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/talos\n" +
		"github.com/devantler-tech/ksail/v7/pkg/cli/cmd/workload\n" +
		"github.com/devantler-tech/ksail/v7/internal/ciharness\n" +
		"github.com/devantler-tech/ksail/v7/pkg/client/oci\n"
	homeGuardSecondShard = "test\n-count=1\n-json\n" +
		"github.com/devantler-tech/ksail/v7/pkg/client/kubescape\n" +
		"github.com/devantler-tech/ksail/v7/pkg/cli/cmd/cluster\n" +
		"github.com/devantler-tech/ksail/v7/internal/gonotices\n" +
		"github.com/devantler-tech/ksail/v7/pkg/cli/cmd/tenant\n" +
		"github.com/devantler-tech/ksail/v7/pkg/client/docker\n" +
		"github.com/devantler-tech/ksail/v7/pkg/client/helm\n" +
		"github.com/devantler-tech/ksail/v7/pkg/svc/provider\n"
)

// TestHomeIsolationGuardWorkflow executes the actual workflow fence. A failed command must not
// turn an unexamined home into a verified one, and retaining its status must
// not short-circuit the existing canary diagnostics or cleanup.
func TestHomeIsolationGuardWorkflow(t *testing.T) {
	t.Parallel()

	workflow := readCIWorkflow(t, ".github/workflows/ci.yaml")
	step := findHarnessStep(t, workflow.Jobs["home-isolation"].Steps,
		"🏠 Verify tests never touch the real home directory")

	for _, test := range []homeGuardCase{
		{name: "successful unchanged home"},
		{
			name: "startup failure", exitCode: 74, wantFailure: true, failureClass: "package",
			diagnostic: "Failed test package: github.com/devantler-tech/ksail/v7/internal/ciharness",
		},
		{
			name: "test failure", exitCode: 1, wantFailure: true, failureClass: "test",
			diagnostic: "Failed test function: github.com/devantler-tech/ksail/v7/internal/ciharness/TestIsolationProbe",
		},
		{
			name: "build failure", exitCode: 1, wantFailure: true, failureClass: "build",
			diagnostic: "Failed test build for package: github.com/devantler-tech/ksail/v7/internal/ciharness/build",
		},
		{name: "interrupted execution", exitCode: 130, wantFailure: true},
		{
			name: "changed kubeconfig", mutation: "kube", wantFailure: true,
			diagnostic: "A test mutated $HOME/.kube/config",
		},
		{
			name: "changed history", mutation: "history", wantFailure: true,
			diagnostic: "A test mutated $HOME/.ksail/switch-history.json",
		},
		{
			name: "added home file", mutation: "add", wantFailure: true,
			diagnostic: "A test created or removed files",
		},
		{
			name: "deleted kubeconfig", mutation: "delete-kube", wantFailure: true,
			diagnostic: "A test mutated $HOME/.kube/config",
		},
		{
			name: "deleted history", mutation: "delete-history", wantFailure: true,
			diagnostic: "A test mutated $HOME/.ksail/switch-history.json",
		},
		{
			name: "deleted canary directory", mutation: "delete-dir", wantFailure: true,
			diagnostic: "A test created or removed files",
		},
		{
			name: "failure still checks canaries", exitCode: 74, mutation: "kube", wantFailure: true,
			diagnostic: "A test mutated $HOME/.kube/config",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			exerciseHomeIsolationGuard(t, step.Run, test)
		})
	}
}

func TestHomeIsolationGuardBuildResourceDiagnostics(t *testing.T) {
	t.Parallel()

	workflow := readCIWorkflow(t, ".github/workflows/ci.yaml")
	step := findHarnessStep(t, workflow.Jobs["home-isolation"].Steps,
		"🏠 Verify tests never touch the real home directory")

	for _, test := range []struct{ class, category string }{
		{"resource-disk", "disk-full"},
		{"resource-disk-uppercase", "disk-full"},
		{"resource-quota", "disk-full"},
		{"resource-memory", "memory-exhausted"},
		{"resource-killed", "tool-killed"},
		{"resource-process", "process-limit"},
	} {
		t.Run(test.class, func(t *testing.T) {
			t.Parallel()

			exerciseHomeIsolationGuard(t, step.Run, homeGuardCase{
				name: test.class, exitCode: 1, wantFailure: true, failureClass: test.class,
				diagnostic: "Go build resource error: " + test.category,
			})
		})
	}
}

// TestHomeIsolationGuardNetworkDiagnostics names a failed test that met a network error, and only
// that test. A download that the stored schemas refuse gets other advice: a rerun cannot help.
func TestHomeIsolationGuardNetworkDiagnostics(t *testing.T) {
	t.Parallel()

	workflow := readCIWorkflow(t, ".github/workflows/ci.yaml")
	step := findHarnessStep(t, workflow.Jobs["home-isolation"].Steps,
		"🏠 Verify tests never touch the real home directory")

	for _, test := range []struct{ class, diagnostic string }{
		{
			"network",
			"Network error in a failed test, a rerun may pass: " +
				"github.com/devantler-tech/ksail/v7/internal/ciharness/TestIsolationProbe\n",
		},
		{
			"refused-download",
			"Refused download in a failed test, a rerun will fail too. Store the missing schema, " +
				"see internal/testutil/schemacache/testdata/README.md: " +
				"github.com/devantler-tech/ksail/v7/internal/ciharness/TestIsolationProbe\n",
		},
		{
			"network-elsewhere",
			"Failed test function: github.com/devantler-tech/ksail/v7/internal/ciharness/TestIsolationProbe",
		},
	} {
		t.Run(test.class, func(t *testing.T) {
			t.Parallel()

			exerciseHomeIsolationGuard(t, step.Run, homeGuardCase{
				name: test.class, exitCode: 1, wantFailure: true, failureClass: test.class,
				diagnostic: test.diagnostic,
			})
		})
	}
}

// TestHomeIsolationGuardFailureCauses reports where and how a test failed, without its output.
// Go names no failed test after a timeout, so the guard finds the one that was running.
func TestHomeIsolationGuardFailureCauses(t *testing.T) {
	t.Parallel()

	workflow := readCIWorkflow(t, ".github/workflows/ci.yaml")
	step := findHarnessStep(t, workflow.Jobs["home-isolation"].Steps,
		"🏠 Verify tests never touch the real home directory")

	for _, test := range []struct{ class, cause string }{
		{"cause-assertion", "probe_test.go:12"},
		{"cause-refused", "connection refused, probe_test.go:12"},
		{"cause-timeout", "timed out, probe_test.go:12"},
	} {
		t.Run(test.class, func(t *testing.T) {
			t.Parallel()

			exerciseHomeIsolationGuard(t, step.Run, homeGuardCase{
				name: test.class, exitCode: 1, wantFailure: true, failureClass: test.class,
				diagnostic: "Cause of a failed test: " +
					"github.com/devantler-tech/ksail/v7/internal/ciharness/TestIsolationProbe: " +
					test.cause + "\n",
			})
		})
	}
}

// TestHomeIsolationGuardRepeatedFailures preserves distinct later failures within the annotation budget.
func TestHomeIsolationGuardRepeatedFailures(t *testing.T) {
	t.Parallel()

	workflow := readCIWorkflow(t, ".github/workflows/ci.yaml")
	step := findHarnessStep(t, workflow.Jobs["home-isolation"].Steps,
		"🏠 Verify tests never touch the real home directory")
	exerciseHomeIsolationGuard(t, step.Run, homeGuardCase{
		name:         "repeated subtests retain later failures",
		exitCode:     1,
		wantFailure:  true,
		failureClass: "repeated",
		diagnostic:   "Failed test build for package: github.com/devantler-tech/ksail/v7/internal/ciharness/build",
	})
}

func TestHomeIsolationGuardRestoresGoBuildCache(t *testing.T) {
	t.Parallel()

	const (
		setupName   = "⚙️ Setup Go"
		restoreName = "♻️ Restore the compiled Go tests from main"
		guardName   = "🏠 Verify tests never touch the real home directory"
	)

	workflow := readCIWorkflow(t, ".github/workflows/ci.yaml")
	steps := workflow.Jobs["home-isolation"].Steps
	sharedRestore := findHarnessStep(t, workflow.Jobs["generate"].Steps, restoreName)
	restore := findHarnessStep(t, steps, restoreName)

	assert.True(t, strings.HasPrefix(restore.Uses, "actions/cache/restore@"))
	assert.Equal(t, sharedRestore.Uses, restore.Uses)
	assert.Equal(t, sharedRestore.With, restore.With)
	assert.Empty(t, restore.If, "both shards must try the same restore")
	assert.Equal(t, "setup-go", findHarnessStep(t, steps, setupName).ID)
	restoreIndex := harnessStepIndex(t, steps, restoreName)
	assert.Less(t, harnessStepIndex(t, steps, setupName), restoreIndex)
	assert.Less(t, restoreIndex, harnessStepIndex(t, steps, guardName))
	assert.Empty(
		t,
		findHarnessStep(t, steps, guardName).If,
		"a cache hit must still run the isolation guard",
	)

	for _, step := range steps {
		assert.False(t, strings.HasPrefix(step.Uses, "actions/cache@") ||
			strings.HasPrefix(
				step.Uses,
				"actions/cache/save@",
			), "step %q must not save a cache", step.Name)
	}
}

func TestHomeIsolationGuardPackageShards(t *testing.T) {
	t.Parallel()

	workflow := readCIWorkflow(t, ".github/workflows/ci.yaml")
	job := workflow.Jobs["home-isolation"]
	step := findHarnessStep(t, job.Steps, "🏠 Verify tests never touch the real home directory")
	assert.Equal(t, map[string]any{
		"fail-fast": false,
		"matrix":    map[string]any{"shard": []any{0, 1}},
	}, job.Strategy)
	assert.Equal(t, "${{ matrix.shard }}", step.Env["HOME_ISOLATION_SHARD"])
	assert.Equal(t, "0", step.Env["CGO_ENABLED"], "the tests must link like the released program")

	for shard, want := range []string{homeGuardFirstShard, homeGuardSecondShard} {
		command, fixture := homeIsolationGuardCommand(t, step.Run, "", "", 0)
		command.Env = append(command.Env, "HOME_ISOLATION_SHARD="+strconv.Itoa(shard))

		output, err := command.CombinedOutput()
		require.NoError(t, err, "%s", output)
		assert.Contains(t, string(output), "build (incl. link and vet) 8s, execution 5s")

		directory, err := os.OpenRoot(fixture)
		require.NoError(t, err)

		args, err := directory.ReadFile("arguments")
		require.NoError(t, directory.Close())
		require.NoError(t, err)
		assert.Equal(t, want, string(args))
	}
}

func TestHomeIsolationGuardRefusesFailedPackageDiscovery(t *testing.T) {
	t.Parallel()

	workflow := readCIWorkflow(t, ".github/workflows/ci.yaml")
	step := findHarnessStep(t, workflow.Jobs["home-isolation"].Steps,
		"🏠 Verify tests never touch the real home directory")
	command, fixture := homeIsolationGuardCommand(t, step.Run, "", "discovery", 0)
	output, err := command.CombinedOutput()
	require.Error(t, err)
	assert.Contains(t, string(output), "Go package discovery failed.")
	assert.NotContains(t, string(output), "PRIVATE_FIXTURE_DETAIL")
	assert.NoFileExists(t, filepath.Join(fixture, "arguments"))

	entries, err := os.ReadDir(filepath.Join(fixture, "tmp"))
	require.NoError(t, err)
	assert.Empty(t, entries)
}

// exerciseHomeIsolationGuard checks execution, privacy, canaries and cleanup.
func exerciseHomeIsolationGuard(t *testing.T, script string, test homeGuardCase) {
	t.Helper()

	command, fixture := homeIsolationGuardCommand(
		t, script, test.mutation, test.failureClass, test.exitCode,
	)
	directory, err := os.OpenRoot(fixture)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, directory.Close()) })

	output, runErr := command.CombinedOutput()
	control, readErr := directory.ReadFile("control")
	require.NoError(t, readErr, "the Go boundary must reach the configured result: %s", output)
	require.Equal(t, strconv.Itoa(test.exitCode), string(control))

	if test.wantFailure {
		require.Error(t, runErr, "an unverified or changed home must fail: %s", output)
	} else {
		require.NoError(t, runErr, "%s", output)
	}

	if test.diagnostic != "" {
		assert.Contains(t, string(output), test.diagnostic)
	}

	assert.NotContains(t, string(output), "PRIVATE_FIXTURE_DETAIL")
	assert.LessOrEqual(t, strings.Count(string(output), "::error::Failed test package:"), 20)
	assert.LessOrEqual(t, strings.Count(string(output), "::error::Failed test "), 20)
	assertHomeFailureClasses(t, string(output), test.failureClass)

	if !strings.HasPrefix(test.failureClass, "resource-") {
		assert.NotContains(t, string(output), "Go build resource error:")
	} else {
		assert.Equal(t, 1, strings.Count(string(output), "Go build resource error:"),
			"a resource failure must emit exactly one deduplicated label")
	}

	// This boundary records only after checking redirected HOME and external
	// cache paths. An early shell failure cannot satisfy a refusal case, and
	// a cached test verdict cannot satisfy the isolation guard.
	arguments, readErr := directory.ReadFile("arguments")
	require.NoError(t, readErr)
	assert.Equal(t, homeGuardFirstShard, string(arguments))

	hashCalls, readErr := directory.ReadFile("hash-calls")
	require.NoError(t, readErr)
	assert.Equal(t, 4, strings.Count(string(hashCalls), "hash\n"))

	for _, name := range []string{"tmp", "real-home"} {
		entries, readErr := os.ReadDir(filepath.Join(fixture, name))
		require.NoError(t, readErr)
		assert.Empty(t, entries, "%s must remain empty after the guard", name)
	}
}

// assertHomeFailureClasses excludes unrelated diagnostics and bounds distinct failure summaries.
func assertHomeFailureClasses(t *testing.T, output, failureClass string) {
	t.Helper()

	counts := []int{
		strings.Count(output, "::error::Failed test package:"),
		strings.Count(output, "::error::Failed test function:"),
		strings.Count(output, "::error::Failed test build for package:"),
	}
	wantCounts := []int{0, 0, 0}

	switch failureClass {
	case "package", "cause-timeout":
		wantCounts[0] = 1
	case "test", "network", "network-elsewhere", "refused-download",
		"cause-assertion", "cause-refused":
		wantCounts[1] = 1
	case "build", "resource-disk", "resource-disk-uppercase", "resource-quota",
		"resource-memory", "resource-killed", "resource-process":
		wantCounts[2] = 1
	case "repeated":
		wantCounts = []int{16, 3, 1}

		assert.Equal(t, 1, strings.Count(output, "::error::Failed test function: "+
			"github.com/devantler-tech/ksail/v7/internal/ciharness/TestIsolationProbe\n"))
	}

	assert.Equal(t, wantCounts, counts,
		"only the selected distinct failure classes should be emitted: %s", output)

	wantNetwork := 0
	if failureClass == "network" {
		wantNetwork = 1
	}

	assert.Equal(t, wantNetwork, strings.Count(output, "Network error in a failed test"),
		"only a test that failed after a network error should be named, once: %s", output)

	wantRefused := 0
	if failureClass == "refused-download" {
		wantRefused = 1
	}

	assert.Equal(t, wantRefused, strings.Count(output, "Refused download in a failed test"),
		"only a test whose download was refused should be named, once: %s", output)

	if strings.HasPrefix(failureClass, "cause-") {
		assert.Equal(t, 1, strings.Count(output, "Cause of a failed test:"),
			"only the failed test should have its cause named, once: %s", output)
	}
}

// homeIsolationGuardCommand isolates the workflow while retaining real hashing.
func homeIsolationGuardCommand(
	t *testing.T,
	script, mutation, failureClass string,
	exitCode int,
) (*exec.Cmd, string) {
	t.Helper()

	fixture := t.TempDir()
	for _, directory := range []string{"bin", "tmp", "real-home"} {
		require.NoError(t, os.Mkdir(filepath.Join(fixture, directory), 0o700))
	}

	mktemp, err := exec.LookPath("mktemp")
	require.NoError(t, err)

	hashProgram, hashErr := exec.LookPath("shasum")
	hashKind := "shasum"

	if hashErr != nil {
		hashProgram, hashErr = exec.LookPath("sha256sum")
		hashKind = "sha256sum"
	}

	require.NoError(t, hashErr)
	writeExecutableStub(t, filepath.Join(fixture, "bin", "go"), homeGuardGoBoundary)
	// Stock macOS provides shasum. The fixture must not require unprefixed
	// GNU coreutils; both backends still calculate the real canary digests.
	writeExecutableStub(t, filepath.Join(fixture, "bin", "sha256sum"), `#!/usr/bin/env bash
set -euo pipefail
printf 'hash\n' >> "$HOME_GUARD_FIXTURE/hash-calls"
if [[ "$HOME_GUARD_HASH_KIND" == shasum ]]; then
  exec "$HOME_GUARD_HASH" -a 256 "$@"
fi
exec "$HOME_GUARD_HASH" "$@"
`)
	// An explicit template with the real utility keeps every temporary file
	// inside this fixture on both developer OSes and CI.
	writeExecutableStub(t, filepath.Join(fixture, "bin", "mktemp"), `#!/usr/bin/env bash
set -euo pipefail
[[ "$#" == 1 && "$1" == -d ]]
exec "$HOME_GUARD_MKTEMP" -d "$HOME_GUARD_FIXTURE/tmp/sandbox.XXXXXXXX"
`)

	command := exec.CommandContext(t.Context(), "bash", "-e", "-o", "pipefail")
	command.Stdin = strings.NewReader(script)

	command.Env = append(os.Environ(),
		"PATH="+filepath.Join(fixture, "bin")+string(os.PathListSeparator)+os.Getenv("PATH"),
		"HOME="+filepath.Join(fixture, "real-home"),
		"TMPDIR="+filepath.Join(fixture, "tmp"),
		"HOME_ISOLATION_SHARD=0",
		"HOME_GUARD_FIXTURE="+fixture,
		"HOME_GUARD_MKTEMP="+mktemp,
		"HOME_GUARD_HASH="+hashProgram,
		"HOME_GUARD_HASH_KIND="+hashKind,
		"HOME_GUARD_EXIT="+strconv.Itoa(exitCode),
		"HOME_GUARD_MUTATION="+mutation,
		"HOME_GUARD_FAILURE_CLASS="+failureClass,
	)

	return command, fixture
}

// Go is the expensive external boundary; all shell fencing, hashing, directory
// comparisons and cleanup execute unchanged from the repository's workflow.
const homeGuardGoBoundary = `#!/usr/bin/env bash
set -euo pipefail
case "$1" in
  env)
    case "$2" in
      GOCACHE) printf '%s/cache\n' "$HOME_GUARD_FIXTURE" ;;
      GOMODCACHE) printf '%s/modules\n' "$HOME_GUARD_FIXTURE" ;;
      GOPATH) printf '%s/gopath\n' "$HOME_GUARD_FIXTURE" ;;
      *) exit 75 ;;
    esac
    ;;
  list)
    [[ "$#" == 2 && "$2" == ./... ]]
    [[ "$HOME" == "$HOME_GUARD_FIXTURE"/tmp/* ]]
    if [[ "$HOME_GUARD_FAILURE_CLASS" == discovery ]]; then
      printf 'PRIVATE_FIXTURE_DETAIL\n' >&2
      exit 75
    fi
    printf 'github.com/devantler-tech/ksail/v7/%s\n' \
      pkg/client/kubescape internal/ciharness pkg/client/helm internal/gonotices \
      pkg/client/docker pkg/cli/cmd/cluster pkg/client/oci pkg/cli/cmd/tenant \
      pkg/svc/provisioner/cluster/talos pkg/cli/cmd/workload pkg/svc/provider
    ;;
  test)
    [[ "$HOME" == "$HOME_GUARD_FIXTURE"/tmp/* ]] || {
      printf 'Unexpected home: %s (fixture %s)\n' "$HOME" "$HOME_GUARD_FIXTURE" >&2
      exit 75
    }
    [[ "$GOCACHE" == "$HOME_GUARD_FIXTURE/cache" ]]
    [[ "$GOMODCACHE" == "$HOME_GUARD_FIXTURE/modules" ]]
    [[ "$GOPATH" == "$HOME_GUARD_FIXTURE/gopath" ]]
    [[ -s "$HOME/.kube/config" && -s "$HOME/.ksail/switch-history.json" ]]
    [[ "$4" == "-debug-actiongraph=$HOME/actions.json" ]]
    printf '%s\n' "$1" "$2" "$3" "${@:5}" >> "$HOME_GUARD_FIXTURE/arguments"
    cat > "$HOME/actions.json" <<'JSON'
[
  {"Mode":"build","TimeStart":"2026-01-01T00:00:00Z","TimeDone":"2026-01-01T00:00:06Z"},
  {"Mode":"link","TimeStart":"2026-01-01T00:00:04Z","TimeDone":"2026-01-01T00:00:08Z"},
  {"Mode":"test run","TimeStart":"2026-01-01T00:00:05Z","TimeDone":"2026-01-01T00:00:10Z"}
]
JSON
    case "$HOME_GUARD_MUTATION" in
      kube) printf 'changed\n' > "$HOME/.kube/config" ;;
      history) printf 'changed\n' > "$HOME/.ksail/switch-history.json" ;;
      add) printf 'new\n' > "$HOME/.kube/new-file" ;;
      delete-kube) rm "$HOME/.kube/config" ;;
      delete-history) rm "$HOME/.ksail/switch-history.json" ;;
      delete-dir) rm -rf "$HOME/.ksail" ;;
      '') ;;
      *) exit 75 ;;
    esac
    printf '%s' "$HOME_GUARD_EXIT" > "$HOME_GUARD_FIXTURE/control"
    if [[ "$HOME_GUARD_EXIT" != 0 ]]; then
      case "$HOME_GUARD_FAILURE_CLASS" in
        package)
          printf '{"Action":"fail","Package":"github.com/devantler-tech/ksail/v7/internal/ciharness"}\n'
          ;;
        test)
          printf '{"Action":"fail","Package":"%s","Test":"%s"}\n' \
            'github.com/devantler-tech/ksail/v7/internal/ciharness' 'TestIsolationProbe/PRIVATE_FIXTURE_DETAIL'
          printf '{"Action":"fail","Package":"%s","Test":"TestIsolationProbe"}\n' \
            'github.com/devantler-tech/ksail/v7/internal/ciharness'
          ;;
        network|refused-download)
          address=127.0.0.1:1080
          if [[ "$HOME_GUARD_FAILURE_CLASS" == refused-download ]]; then address=127.0.0.1:1; fi
          for ((i = 0; i < 3; i++)); do
            printf '{"Action":"output","Package":"%s","Test":"%s/PRIVATE_FIXTURE_DETAIL_%s","Output":"%s"}\n' \
              'github.com/devantler-tech/ksail/v7/internal/ciharness' TestIsolationProbe "$i" \
              "PRIVATE_FIXTURE_DETAIL giving up after 3 attempt(s): dial tcp $address: connection refused"
            printf '{"Action":"fail","Package":"%s","Test":"TestIsolationProbe/PRIVATE_FIXTURE_DETAIL_%s"}\n' \
              'github.com/devantler-tech/ksail/v7/internal/ciharness' "$i"
          done
          printf '{"Action":"fail","Package":"%s","Test":"TestIsolationProbe"}\n' \
            'github.com/devantler-tech/ksail/v7/internal/ciharness'
          ;;
        network-elsewhere)
          for test in TestPassingProbe TestIsolationProbe/PRIVATE_FIXTURE_DETAIL; do
            printf '{"Action":"output","Package":"%s","Test":"%s","Output":"dial: i/o timeout"}\n' \
              'github.com/devantler-tech/ksail/v7/internal/ciharness' "$test"
            printf '{"Action":"pass","Package":"%s","Test":"%s"}\n' \
              'github.com/devantler-tech/ksail/v7/internal/ciharness' "$test"
          done
          printf '{"Action":"fail","Package":"%s","Test":"TestIsolationProbe"}\n' \
            'github.com/devantler-tech/ksail/v7/internal/ciharness'
          ;;
        cause-assertion|cause-refused|cause-timeout)
          case "$HOME_GUARD_FAILURE_CLASS" in
            cause-assertion) message='PRIVATE_FIXTURE_DETAIL' ;;
            cause-refused) message='dial tcp PRIVATE_FIXTURE_DETAIL: connect: connection refused' ;;
            cause-timeout) message='panic: test timed out after 10m0s' ;;
          esac
          # The passing test beside it has a place and an error too. Neither may be reported.
          printf '{"Action":"output","Package":"%s","Test":"TestPassingProbe","Output":"%s"}\n' \
            'github.com/devantler-tech/ksail/v7/internal/ciharness' '    passing_test.go:7: EOF\\n'
          printf '{"Action":"pass","Package":"%s","Test":"TestPassingProbe"}\n' \
            'github.com/devantler-tech/ksail/v7/internal/ciharness'
          for output in "    probe_test.go:12: PRIVATE_FIXTURE_DETAIL\\n" "$message\\n"; do
            printf '{"Action":"output","Package":"%s","Test":"%s","Output":"%s"}\n' \
              'github.com/devantler-tech/ksail/v7/internal/ciharness' \
              TestIsolationProbe/PRIVATE_FIXTURE_DETAIL "$output"
          done
          if [[ "$HOME_GUARD_FAILURE_CLASS" == cause-timeout ]]; then
            printf '{"Action":"fail","Package":"%s"}\n' \
              'github.com/devantler-tech/ksail/v7/internal/ciharness'
          else
            printf '{"Action":"fail","Package":"%s","Test":"TestIsolationProbe/PRIVATE_FIXTURE_DETAIL"}\n' \
              'github.com/devantler-tech/ksail/v7/internal/ciharness'
          fi
          ;;
        build)
          printf '{"Action":"fail","Package":"%s","FailedBuild":"%s"}\n' \
            'github.com/devantler-tech/ksail/v7/internal/ciharness/build' 'PRIVATE_FIXTURE_DETAIL'
          ;;
        resource-disk|resource-disk-uppercase|resource-quota|resource-memory|resource-killed|resource-process)
          case "$HOME_GUARD_FAILURE_CLASS" in
            resource-disk) message='write PRIVATE_FIXTURE_DETAIL: no space left on device' ;;
            resource-disk-uppercase) message='write PRIVATE_FIXTURE_DETAIL: No space left on device' ;;
            resource-quota) message='write PRIVATE_FIXTURE_DETAIL: disk quota exceeded' ;;
            resource-memory) message='runtime: out of memory PRIVATE_FIXTURE_DETAIL' ;;
            resource-killed) message='PRIVATE_FIXTURE_DETAIL: compile: signal: killed' ;;
            resource-process) message='runtime: failed to create new OS thread PRIVATE_FIXTURE_DETAIL' ;;
          esac
          for ((i = 0; i < 3; i++)); do
            printf '{"Action":"build-output","ImportPath":"PRIVATE_FIXTURE_DETAIL","Output":"%s"}\n' "$message"
          done
          printf '{"Action":"fail","Package":"%s","FailedBuild":"PRIVATE_FIXTURE_DETAIL"}\n' \
            'github.com/devantler-tech/ksail/v7/internal/ciharness/build'
          ;;
        repeated)
          for ((i = 0; i < 50; i++)); do
            printf '{"Action":"fail","Package":"%s","Test":"TestIsolationProbe/PRIVATE_FIXTURE_DETAIL_%s"}\n' \
              'github.com/devantler-tech/ksail/v7/internal/ciharness' "$i"
          done
          printf '{"Action":"fail","Package":"%s","Test":"TestIsolationProbe"}\n' \
            'github.com/devantler-tech/ksail/v7/internal/ciharness'
          printf '{"Action":"fail","Package":"%s","Test":"TestIsolationProbe"}\n' \
            'github.com/devantler-tech/ksail/v7/internal/ciharness/other'
          printf '{"Action":"fail","Package":"%s","Test":"TestOtherProbe"}\n' \
            'github.com/devantler-tech/ksail/v7/internal/ciharness'
          printf '{"Action":"fail","Package":"%s","FailedBuild":"%s"}\n' \
            'github.com/devantler-tech/ksail/v7/internal/ciharness/build' 'PRIVATE_FIXTURE_DETAIL'
          for ((i = 0; i < 50; i++)); do
            printf '{"Action":"fail","Package":"%s/package%s"}\n' \
              'github.com/devantler-tech/ksail/v7/internal/ciharness' "$i"
          done
          ;;
        '') ;;
        *) exit 75 ;;
      esac
      printf 'FAIL\tgithub.com/devantler-tech/ksail/v7/PRIVATE_FIXTURE_DETAIL\t0.001s\n'
      printf '{"Action":"output","Output":"FAIL github.com/devantler-tech/ksail/v7/PRIVATE_FIXTURE_DETAIL"}\n'
      printf '{"Action":"output","Output":"PRIVATE_FIXTURE_DETAIL: no space left on device"}\n'
      printf '{"Action":"fail","Package":"github.com/devantler-tech/ksail/v7/PRIVATE_FIXTURE_DETAIL","Test":"x"}\n'
      printf 'PRIVATE_FIXTURE_DETAIL\n'
      for ((i = 0; i < 100; i++)); do printf 'package summary\n'; done
      printf 'PRIVATE_FIXTURE_DETAIL\n'
    fi
    exit "$HOME_GUARD_EXIT"
    ;;
  *) exit 75 ;;
esac
`
