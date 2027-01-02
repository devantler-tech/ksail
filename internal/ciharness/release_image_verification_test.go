package ciharness_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const releaseImageVerifierScript = ".github/scripts/verify-release-images.sh"

func TestReleaseImageVerificationRunsBeforeArchiveChecks(t *testing.T) {
	t.Parallel()

	job := readReleaseJobs(t)["goreleaser"]
	publish := harnessStepIndex(t, job.Steps, "🏗️ Run GoReleaser")
	verify := harnessStepIndex(t, job.Steps, "🔎 Verify published image signatures")
	archive := harnessStepIndex(t, job.Steps, "🔎 Verify CLI archive Go notices")
	step := job.Steps[verify]

	assert.Less(t, publish, verify)
	assert.Less(t, verify, archive)
	assert.Equal(t, "needs.validate-release-ref.outputs.release-mode == 'build'", step.If)
	assert.Equal(t, "bash "+releaseImageVerifierScript, strings.TrimSpace(step.Run))
	assert.False(t, job.ContinueOnError)
	assert.False(t, step.ContinueOnError)
	assert.True(
		t,
		contractFilterMatches(t, changesFilterPatterns(t, "release-config"), releaseImageVerifierScript),
		"script-only edits must execute their contract tests",
	)
}

const (
	releaseImageTag    = "v7.202.4-rc.1"
	releaseImageRef    = "refs/tags/" + releaseImageTag
	releaseImageSHA    = "0123456789abcdef0123456789abcdef01234567"
	releaseCLIDigest   = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	releaseSteerDigest = "sha256:abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789"
)

type releaseImageVerificationCase struct {
	name, ref, sha, cliDigest, failure string
	callCount                          int
	wantSuccess                        bool
}

func releaseImageVerificationCases() []releaseImageVerificationCase {
	return []releaseImageVerificationCase{
		{"both images verified", releaseImageRef, releaseImageSHA, releaseCLIDigest, "", 4, true},
		{"branch ref", "refs/heads/main", releaseImageSHA, releaseCLIDigest, "", 0, false},
		{"incompatible tag", releaseImageRef + "+build", releaseImageSHA, releaseCLIDigest, "", 0, false},
		{"missing SHA", releaseImageRef, "", releaseCLIDigest, "", 0, false},
		{"short SHA", releaseImageRef, releaseImageSHA[:39], releaseCLIDigest, "", 0, false},
		{
			"uppercase SHA", releaseImageRef, strings.ToUpper(releaseImageSHA), releaseCLIDigest,
			"", 0, false,
		},
		{"non-hex SHA", releaseImageRef, strings.Repeat("g", 40), releaseCLIDigest, "", 0, false},
		{"failed inspect", releaseImageRef, releaseImageSHA, releaseCLIDigest, "inspect", 1, false},
		{"missing digest", releaseImageRef, releaseImageSHA, "", "", 1, false},
		{"invalid digest", releaseImageRef, releaseImageSHA, "sha256:bad", "", 1, false},
		{
			"multiple digests", releaseImageRef, releaseImageSHA,
			releaseCLIDigest + "\n" + releaseSteerDigest, "", 1, false,
		},
		{
			"CLI verification failed", releaseImageRef, releaseImageSHA, releaseCLIDigest,
			"cli-signature", 2, false,
		},
		{
			"Steer verification failed", releaseImageRef, releaseImageSHA, releaseCLIDigest,
			"steer-signature", 4, false,
		},
	}
}

func TestReleaseImageVerifierFailsClosed(t *testing.T) {
	t.Parallel()
	requireTestExecutable(t, "bash")

	for _, testCase := range releaseImageVerificationCases() {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			command, record := releaseImageVerifierCommand(t, testCase)
			output, err := command.CombinedOutput()
			if testCase.wantSuccess {
				require.NoErrorf(t, err, "valid images rejected: %s", output)
			} else {
				require.Errorf(t, err, "invalid input or failed verification accepted: %s", output)
			}

			calls, readErr := os.ReadFile(record) //nolint:gosec // Test-owned recording file.
			require.NoError(t, readErr)
			assert.Equal(t,
				strings.Join(releaseImageExpectedCalls()[:testCase.callCount], "\n"),
				strings.TrimSuffix(string(calls), "\n"),
				"unexpected Docker or Cosign calls",
			)
		})
	}
}

func releaseImageExpectedCalls() []string {
	const inspect = "docker|buildx|imagetools|inspect|--format|{{.Manifest.Digest}}|"
	const verify = "cosign|verify|--certificate-identity|" +
		"https://github.com/devantler-tech/ksail/.github/workflows/cd.yaml@" + releaseImageRef +
		"|--certificate-oidc-issuer|https://token.actions.githubusercontent.com" +
		"|--certificate-github-workflow-sha|" + releaseImageSHA + "|"

	return []string{
		inspect + "ghcr.io/devantler-tech/ksail:" + releaseImageTag,
		verify + "ghcr.io/devantler-tech/ksail@" + releaseCLIDigest,
		inspect + "ghcr.io/devantler-tech/ksail-steer:" + releaseImageTag,
		verify + "ghcr.io/devantler-tech/ksail-steer@" + releaseSteerDigest,
	}
}

func releaseImageVerifierCommand(
	t *testing.T,
	testCase releaseImageVerificationCase,
) (*exec.Cmd, string) {
	t.Helper()

	directory := t.TempDir()
	record := filepath.Join(directory, "calls")
	require.NoError(t, os.WriteFile(record, nil, 0o600))
	writeExecutableStub(t, filepath.Join(directory, "docker"), `#!/bin/sh
{ printf 'docker'; printf '|%s' "$@"; printf '\n'; } >>"$IMAGE_TEST_RECORD"
case "${6-}" in
  ghcr.io/devantler-tech/ksail:*)
    printf '%s\n' "$IMAGE_TEST_CLI_DIGEST"
    if [ "$IMAGE_TEST_FAILURE" = inspect ]; then exit 1; fi ;;
  ghcr.io/devantler-tech/ksail-steer:*)
    printf '%s\n' "$IMAGE_TEST_STEER_DIGEST" ;;
  *) exit 99 ;;
esac
`)
	writeExecutableStub(t, filepath.Join(directory, "cosign"), `#!/bin/sh
{ printf 'cosign'; printf '|%s' "$@"; printf '\n'; } >>"$IMAGE_TEST_RECORD"
case "$IMAGE_TEST_FAILURE:${8-}" in
  cli-signature:ghcr.io/devantler-tech/ksail@*|steer-signature:ghcr.io/devantler-tech/ksail-steer@*)
    exit 1 ;;
esac
`)

	command := exec.CommandContext(t.Context(), "bash", releaseImageVerifierScript)
	command.Dir = filepath.Join("..", "..")
	command.Env = []string{
		"PATH=" + directory + string(os.PathListSeparator) + os.Getenv("PATH"),
		"HOME=" + directory,
		"GITHUB_REF=" + testCase.ref,
		"GITHUB_SHA=" + testCase.sha,
		"IMAGE_TEST_RECORD=" + record,
		"IMAGE_TEST_CLI_DIGEST=" + testCase.cliDigest,
		"IMAGE_TEST_STEER_DIGEST=" + releaseSteerDigest,
		"IMAGE_TEST_FAILURE=" + testCase.failure,
	}

	return command, record
}
