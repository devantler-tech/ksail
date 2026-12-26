package ciharness_test

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func mirrorArchiveNames() []string {
	return []string{
		"docker.io.tar",
		"ghcr.io.tar",
		"quay.io.tar",
		"registry.k8s.io.tar",
		"ecr-public.aws.com.tar",
	}
}

func TestMirrorRestoreReusesSuppliedCacheKey(t *testing.T) {
	t.Parallel()

	action := readCompositeAction(t, ".github/actions/restore-mirror-cache/action.yaml")
	inventory := findHarnessStep(t, action.Runs.Steps, "📋 Extract images for cache key computation")
	require.Equal(t, "inputs.cache-key == ''", inventory.If)
	keys := findHarnessStep(t, action.Runs.Steps, "🔑 Generate cache key")
	require.Equal(t, "${{ inputs.cache-key }}", keys.Env["PRODUCER_CACHE_KEY"])
	restore := findHarnessStep(t, action.Runs.Steps, "📥 Restore mirror cache")
	require.Equal(t, "${{ steps.generate-key.outputs.cache-key }}", restore.With["key"])

	run := func(key, inventoryHash, want string) {
		t.Helper()

		directory, err := os.OpenRoot(t.TempDir())
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, directory.Close()) })

		outputFile := filepath.Join(directory.Name(), "outputs")
		command := exec.CommandContext(t.Context(), "bash", "-e", "-o", "pipefail")
		command.Dir = "../.."
		command.Stdin = strings.NewReader(keys.Run)

		command.Env = append(os.Environ(), "GITHUB_OUTPUT="+outputFile,
			"PRODUCER_CACHE_KEY="+key, "IMAGES_HASH="+inventoryHash,
			"CACHE_VERSION=v1", "RUNNER_OS=Linux", "RUNNER_ARCH=X64")
		output, err := command.CombinedOutput()
		require.NoError(t, err, "%s", output)
		written, err := directory.ReadFile("outputs")
		require.NoError(t, err)

		assert.Equal(t, "cache-key="+want+"\n", string(written))
	}

	run("mirror-repair-key", "", "mirror-repair-key")
	run("", "0123456789ab", "mirror-cache-v1-m7-0123456789ab-Linux-X64")
}

// TestMirrorCachePersistenceRequiresDefaultBranch checks reusable cache scope.
// A PR-scoped multi-GB mirror entry duplicates the mandatory producer artifact
// and cannot be reused by other PRs. Exercise the policy rather than assuming
// a successful cache save means the repository stays within its storage budget.
func TestMirrorCachePersistenceRequiresDefaultBranch(t *testing.T) {
	t.Parallel()

	action := readCompositeAction(t, ".github/actions/warm-mirror-cache/action.yaml")
	policy := findHarnessStep(t, action.Runs.Steps, "🧭 Select reusable mirror cache writes")
	save := findHarnessStep(t, action.Runs.Steps, "💾 Save mirror cache")
	require.Equal(
		t,
		"inputs.cold-run != 'true' && steps.cache-policy.outputs.save == 'true' && "+
			"steps.check-cache.outputs.complete != 'true'",
		save.If,
		"the persistence decision must gate the large cache write",
	)
	require.Equal(t, "${{ github.event.repository.default_branch }}", policy.Env["DEFAULT_BRANCH"])

	for _, test := range []struct {
		name, event, ref, defaultBranch, want string
	}{
		{"pull request", "pull_request", "refs/pull/42/merge", "main", "save=false\n"},
		{"PR with branch ref", "pull_request", "refs/heads/main", "main", "save=false\n"},
		{"default dispatch", "workflow_dispatch", "refs/heads/main", "main", "save=true\n"},
		{"default push", "push", "refs/heads/trunk", "trunk", "save=true\n"},
		{"other branch", "workflow_dispatch", "refs/heads/feature", "main", "save=false\n"},
		{"tag", "push", "refs/tags/main", "main", "save=false\n"},
		{"missing metadata", "push", "refs/heads/", "", "save=false\n"},
		{"unsupported event", "pull_request_target", "refs/heads/main", "main", "save=false\n"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			directory, err := os.OpenRoot(t.TempDir())
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, directory.Close()) })

			outputFile := filepath.Join(directory.Name(), "outputs")
			command := exec.CommandContext(t.Context(), "bash", "-e", "-o", "pipefail")
			command.Stdin = strings.NewReader(policy.Run)

			command.Env = append(os.Environ(), "GITHUB_OUTPUT="+outputFile,
				"GITHUB_EVENT_NAME="+test.event, "GITHUB_REF="+test.ref,
				"DEFAULT_BRANCH="+test.defaultBranch)
			output, err := command.CombinedOutput()
			require.NoError(t, err, "%s", output)
			decision, err := directory.ReadFile("outputs")
			require.NoError(t, err)
			assert.Equal(t, test.want, string(decision))
		})
	}
}

func TestAnonymousDockerHubTrialUsesFreshImagesThroughTheMatrix(t *testing.T) {
	t.Parallel()

	const optIn = "${{ inputs.dockerhub_anonymous && 'true' || 'false' }}"

	workflow := readCIWorkflow(t, ".github/workflows/ci.yaml")
	producer := workflow.Jobs["warm-mirror-cache"]
	matrix := workflow.Jobs["system-test-docker"]

	for _, steps := range [][]harnessStep{producer.Steps, matrix.Steps} {
		login := findHarnessStep(t, steps, "🔐 Login to Docker Hub")
		assert.Equal(
			t,
			"${{ !inputs.dockerhub_anonymous && !inputs.dockerhub_anonymous_warm && vars.DOCKERHUB_USERNAME != '' }}",
			login.If,
		)

		config := findHarnessStep(t, steps, "Use anonymous registry configuration")
		assert.Equal(t, "inputs.dockerhub_anonymous || inputs.dockerhub_anonymous_warm", config.If)
		assert.Equal(t, "bash .github/scripts/use-anonymous-registry-config.sh", config.Run)
	}

	warm := findHarnessStep(t, producer.Steps, "🔥 Warm mirror cache")
	assert.Equal(t, optIn, warm.With["cold-run"])
	restore := findHarnessStep(t, matrix.Steps, "📥 Restore Mirror Cache")
	assert.Equal(t, optIn, restore.With["run-artifact-only"])
	assert.Equal(
		t,
		"${{ needs.warm-mirror-cache.outputs.artifact-ids }}",
		restore.With["artifact-ids"],
	)
	nested := findHarnessStep(t, matrix.Steps, "🧪 Run KSail System Test")
	assert.Equal(
		t,
		"${{ !inputs.dockerhub_anonymous && !inputs.dockerhub_anonymous_warm && vars.DOCKERHUB_USERNAME || '' }}",
		nested.With["dockerhub-user"],
	)
	assert.Equal(
		t,
		"${{ !inputs.dockerhub_anonymous && !inputs.dockerhub_anonymous_warm && secrets.DOCKERHUB_TOKEN || '' }}",
		nested.With["dockerhub-token"],
	)

	producerAction := readCompositeAction(t, ".github/actions/warm-mirror-cache/action.yaml")
	for _, step := range producerAction.Runs.Steps {
		if strings.HasPrefix(step.Uses, "actions/cache/") {
			assert.Contains(t, step.If, "inputs.cold-run != 'true'", step.Name)
		}
	}

	consumerAction := readCompositeAction(t, ".github/actions/restore-mirror-cache/action.yaml")
	artifactGuard := findHarnessStep(t, consumerAction.Runs.Steps, "🔍 Require producer artifact")
	assert.Contains(t, artifactGuard.Env["REQUIRE_ARTIFACT"], "inputs.run-artifact-only == 'true'")

	for _, name := range []string{
		"📥 Download node images", "🐳 Load KWOK control plane images", "🐳 Load distribution node images",
	} {
		assert.Equal(
			t,
			"inputs.run-artifact-only != 'true' && inputs.node-images-artifact-id != ''",
			findHarnessStep(t, consumerAction.Runs.Steps, name).If,
		)
	}
}

func TestAnonymousWarmTrialRequiresMainImages(t *testing.T) {
	t.Parallel()

	jobs := readCIWorkflow(t, ".github/workflows/ci.yaml").Jobs
	conflict := findHarnessStep(
		t,
		jobs["warm-mirror-cache"].Steps,
		"Reject conflicting anonymous trials",
	)
	assert.Equal(t, "inputs.dockerhub_anonymous && inputs.dockerhub_anonymous_warm", conflict.If)
	assert.Contains(t, conflict.Run, "exit 1")
	warm := findHarnessStep(t, jobs["warm-mirror-cache"].Steps, "🔥 Warm mirror cache")
	assert.Equal(
		t,
		"${{ inputs.dockerhub_anonymous_warm && 'true' || 'false' }}",
		warm.With["require-main-images"],
	)

	for _, name := range []string{
		"📥 Restore Mirror Cache", "🔁 Restore Mirror Cache again", "🔁 Restore Mirror Cache a last time",
	} {
		step := findHarnessStep(t, jobs["system-test-docker"].Steps, name)
		assert.Equal(
			t,
			"${{ inputs.dockerhub_anonymous_warm && (matrix.distribution == 'KWOK' && 'kwok' || 'distribution') || '' }}",
			step.With["required-node-bundle"],
		)
	}

	gate := findHarnessStep(
		t,
		jobs["require-checks-in-pr"].Steps,
		"Require the anonymous Docker Hub trial",
	)
	assert.Equal(t, "inputs.dockerhub_anonymous || inputs.dockerhub_anonymous_warm", gate.If)
}

func TestAnonymousWarmProducerRejectsCacheFallback(t *testing.T) {
	t.Parallel()

	action := readCompositeAction(t, ".github/actions/warm-mirror-cache/action.yaml")
	assert.Equal(t, "false", action.Inputs["require-main-images"].Default)
	steps := action.Runs.Steps
	check := findHarnessStep(t, steps, "Require validated images from main")
	assert.Equal(t, "inputs.require-main-images == 'true'", check.If)
	assert.Equal(t, "${{ steps.reuse.outputs.reused }}", check.Env["REUSED"])
	assert.Equal(t, "${{ steps.check-cache.outputs.complete }}", check.Env["COMPLETE"])
	assert.Less(t, harnessStepIndex(t, steps, "🔍 Check if cache is complete"),
		harnessStepIndex(t, steps, check.Name))
	assert.Less(t, harnessStepIndex(t, steps, check.Name),
		harnessStepIndex(t, steps, "🐳 Create mirror registries"))

	for _, trial := range []struct{ reused, complete string }{
		{"true", "true"}, {"", "true"}, {"true", "false"}, {"true", ""}, {"", ""},
	} {
		cmd := exec.CommandContext(t.Context(), "bash", "-eu")
		cmd.Env = []string{"REUSED=" + trial.reused, "COMPLETE=" + trial.complete}
		cmd.Stdin = strings.NewReader(check.Run)
		out, err := cmd.CombinedOutput()

		if trial.reused == "true" && trial.complete == "true" {
			require.NoError(t, err, "%s", out)
		} else {
			require.Error(t, err)
			require.Contains(t, string(out), "requires validated images from main")
		}
	}
}

func anonymousWarmNodeSteps(t *testing.T) []harnessStep {
	t.Helper()

	restore := readCompositeAction(t, ".github/actions/restore-mirror-cache/action.yaml")
	assert.Empty(t, restore.Inputs["required-node-bundle"].Default)
	guard := findHarnessStep(t, restore.Runs.Steps, "🔍 Require producer artifact")
	kwok := findHarnessStep(t, restore.Runs.Steps, "🐳 Load KWOK control plane images")
	nodes := findHarnessStep(t, restore.Runs.Steps, "🐳 Load distribution node images")
	assert.Equal(t, "${{ inputs.node-images-artifact-id }}", guard.Env["NODE_ID"])
	assert.Equal(t, "${{ inputs.run-artifact-only }}", guard.Env["ARTIFACT_ONLY"])

	for _, step := range []harnessStep{guard, kwok, nodes} {
		assert.Equal(t, "${{ inputs.required-node-bundle }}", step.Env["REQUIRED_BUNDLE"])
	}

	return []harnessStep{guard, kwok, nodes}
}

const warmNodeDockerStub = `#!/bin/bash
set -eu
case "$1" in
load) [[ -s "$3" && "$MODE" != load-error ]] ;;
image)
	[[ "$2" == inspect && "$3" == *@sha256:* ]]
	case "$MODE" in
	registered) grep -Fxq -- "$3" "$NODE_DIR/registered" ;;
	refused|unresolved) exit 1 ;;
	esac ;;
pull)
	[[ "$2" == *@sha256:* && "$3" == --quiet ]]
	case "$MODE" in
	registered) printf '%s\n' "$2" >>"$NODE_DIR/registered" ;;
	unresolved) exit 0 ;;
	*) exit 1 ;;
	esac ;;
*) exit 99 ;;
esac
`

type warmNodeTrial struct {
	name, bundle, id, only, mode string
	wantError                    bool
}

func TestAnonymousWarmNodeBundle(t *testing.T) {
	t.Parallel()

	steps := anonymousWarmNodeSteps(t)

	for _, trial := range []warmNodeTrial{
		{"unknown bundle", "other", "42", "false", "present", true},
		{"missing id", "distribution", "", "false", "present", true},
		{"malformed id", "distribution", "12,34", "false", "present", true},
		{"node download disabled", "distribution", "42", "true", "present", true},
		{"KWOK", "kwok", "42", "false", "kwok", false},
		{"wrong distribution bundle", "distribution", "42", "false", "kwok", true},
		{"wrong KWOK bundle", "kwok", "42", "false", "present", true},
		{"missing archive", "distribution", "42", "false", "incomplete", true},
		{"load error", "distribution", "42", "false", "load-error", true},
		{"tag without digest", "distribution", "42", "false", "tag-only", true},
		{"refused", "distribution", "42", "false", "refused", true},
		{"unresolved after pull", "distribution", "42", "false", "unresolved", true},
		{"all digests present", "distribution", "42", "false", "present", false},
		{"registered after pull", "distribution", "42", "false", "registered", false},
		{"ordinary fallback", "", "42", "false", "refused", false},
	} {
		t.Run(trial.name, func(t *testing.T) {
			t.Parallel()

			runWarmNodeTrial(t, trial, steps)
		})
	}
}

func warmNodeFixture(t *testing.T, mode string) string {
	t.Helper()

	dir, err := os.OpenRoot(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, dir.Close()) })
	writeExecutableStub(t, filepath.Join(dir.Name(), "docker"), warmNodeDockerStub)

	archives := []string{"k3s-node", "kind-node", "talos-node"}

	switch mode {
	case "kwok":
		archives = []string{"kwok-control-plane"}
	case "incomplete":
		archives = archives[:2]
	case "tag-only":
		require.NoError(t, dir.WriteFile("Dockerfile", []byte("FROM example:latest\n"), 0o600))
	}

	for _, name := range archives {
		require.NoError(t, dir.WriteFile(name+".tar", []byte("image"), 0o600))
	}

	return dir.Name()
}

func runWarmNodeTrial(t *testing.T, trial warmNodeTrial, steps []harnessStep) {
	t.Helper()

	dir := warmNodeFixture(t, trial.mode)

	replace := strings.NewReplacer("/tmp/node-images", "${NODE_DIR}")
	if trial.mode == "tag-only" {
		replace = strings.NewReplacer("/tmp/node-images", "${NODE_DIR}",
			"pkg/fsutil/configmanager/k3d/Dockerfile", "${NODE_DIR}/Dockerfile")
	}

	for _, step := range steps {
		cmd := exec.CommandContext(t.Context(), "bash", "-e", "-o", "pipefail")
		cmd.Dir = "../.."
		cmd.Env = []string{
			"PATH=" + dir + ":/usr/bin:/bin", "NODE_DIR=" + dir, "MODE=" + trial.mode,
			"REQUIRED_BUNDLE=" + trial.bundle, "NODE_ID=" + trial.id, "ARTIFACT_ONLY=" + trial.only,
			"REQUIRE_ARTIFACT=true", "CACHE_KEY=mirror-fixture", "ARTIFACT_IDS=12,34,56,78",
		}
		cmd.Stdin = strings.NewReader(replace.Replace(step.Run))

		out, err := cmd.CombinedOutput()
		if err != nil {
			require.True(t, trial.wantError, "%s: %s", step.Name, out)
			require.Contains(t, string(out), "::error::")
			require.NotContains(t, string(out), "Provisioner will attempt")

			return
		}

		if trial.mode == "registered" && step.Name == "🐳 Load distribution node images" {
			require.Equal(t, 3, strings.Count(string(out), "Digest reference registered:"))
		}
	}

	require.False(t, trial.wantError, "accepted an unqualified warm restore")
}

func TestAnonymousDockerRegistryConfigurationDoesNotReuseAmbientAuth(t *testing.T) {
	t.Parallel()

	directory, err := os.OpenRoot(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, directory.Close()) })

	ambient := filepath.Join(directory.Name(), "config.json")
	environment := filepath.Join(directory.Name(), "job-environment")

	require.NoError(
		t,
		directory.WriteFile("config.json", []byte(`{"auths":{"fixture.invalid":{}}}`), 0o600),
	)

	command := exec.CommandContext(
		t.Context(),
		"bash",
		"../../.github/scripts/use-anonymous-registry-config.sh",
	)

	command.Env = append(os.Environ(), "RUNNER_TEMP="+directory.Name(), "GITHUB_ENV="+environment,
		"DOCKER_CONFIG="+directory.Name(), "REGISTRY_AUTH_FILE="+ambient)
	output, err := command.CombinedOutput()
	require.NoError(t, err, "%s", output)

	written, err := directory.ReadFile("job-environment")
	require.NoError(t, err)

	lines := strings.Split(strings.TrimSpace(string(written)), "\n")
	require.Len(t, lines, 2)
	config := strings.TrimPrefix(lines[0], "DOCKER_CONFIG=")
	require.NotEqual(t, directory.Name(), config)
	clean := filepath.Join(config, "config.json")
	assert.Equal(t, "REGISTRY_AUTH_FILE="+clean, lines[1])
	relative, err := filepath.Rel(directory.Name(), clean)
	require.NoError(t, err)
	contents, err := directory.ReadFile(relative)
	require.NoError(t, err)
	assert.JSONEq(t, `{"auths":{}}`, string(contents))
}

func mirrorArchiveFixture(t *testing.T) *os.Root {
	t.Helper()
	directory, err := os.OpenRoot(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, directory.Close()) })

	for _, name := range mirrorArchiveNames() {
		var contents bytes.Buffer

		archive := tar.NewWriter(&contents)
		payload := []byte("validated image data")
		require.NoError(
			t,
			archive.WriteHeader(
				&tar.Header{Name: "image-data", Mode: 0o600, Size: int64(len(payload))},
			),
		)
		_, err = archive.Write(payload)
		require.NoError(t, err)
		require.NoError(t, archive.Close())
		require.NoError(t, directory.WriteFile(name, contents.Bytes(), 0o600))
	}

	return directory
}

func replaceMirrorArchiveWithSymlink(t *testing.T, directory *os.Root, name string) {
	t.Helper()

	other := "docker.io.tar"
	if name == other {
		other = "ghcr.io.tar"
	}

	require.NoError(t, directory.Remove(name))
	require.NoError(t, directory.Symlink(other, name))
}

func runMirrorProducerValidation(t *testing.T, directory *os.Root) (string, error) {
	t.Helper()
	action := readCompositeAction(t, ".github/actions/warm-mirror-cache/action.yaml")
	step := findHarnessStep(t, action.Runs.Steps, "🔍 Verify all mirror volumes exported")
	actionPath, err := filepath.Abs(
		filepath.Join("..", "..", ".github", "actions", "warm-mirror-cache"),
	)
	require.NoError(t, err)
	command := exec.CommandContext(t.Context(), "bash", "-e", "-o", "pipefail")
	command.Stdin = strings.NewReader(
		strings.ReplaceAll(step.Run, "/tmp/mirror-cache", `"$FIXTURE_MIRROR_DIR"`),
	)

	command.Env = append(os.Environ(), "GITHUB_ACTION_PATH="+actionPath, "CACHE_KEY=mirror-fixture",
		"FIXTURE_MIRROR_DIR="+directory.Name())
	output, err := command.CombinedOutput()

	return string(output), err
}

// Exercise the restored-cache decision with controlled successful registry probes.
func runMirrorCacheCompleteness(t *testing.T, directory *os.Root) (string, error) {
	t.Helper()
	action := readCompositeAction(t, ".github/actions/warm-mirror-cache/action.yaml")
	step := findHarnessStep(t, action.Runs.Steps, "🔍 Check if cache is complete")
	actionPath, err := filepath.Abs(
		filepath.Join("..", "..", ".github", "actions", "warm-mirror-cache"),
	)
	require.NoError(t, err)
	bin := t.TempDir()
	writeExecutableStub(t, filepath.Join(bin, "docker"), "#!/bin/sh\nexit 0\n")
	writeExecutableStub(t, filepath.Join(bin, "curl"), "#!/bin/sh\nexit 0\n")
	require.NoError(t, directory.WriteFile("images", nil, 0o600))
	command := exec.CommandContext(t.Context(), "bash", "-e", "-o", "pipefail")
	command.Stdin = strings.NewReader(strings.NewReplacer(
		"/tmp/mirror-cache", `"$FIXTURE_MIRROR_DIR"`,
		"/tmp/all-images.txt", `"$FIXTURE_IMAGES"`,
	).Replace(step.Run))

	command.Env = append(os.Environ(), "GITHUB_ACTION_PATH="+actionPath,
		"CACHE_KEY=mirror-fixture", "GITHUB_RUN_ID=503", "GITHUB_RUN_ATTEMPT=2",
		"PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"),
		"FIXTURE_MIRROR_DIR="+directory.Name(),
		"FIXTURE_IMAGES="+filepath.Join(directory.Name(), "images"),
		"GITHUB_OUTPUT="+filepath.Join(directory.Name(), "outputs"))
	output, err := command.CombinedOutput()

	return string(output), err
}

func TestMirrorRestoredCacheRepairsInvalidArchives(t *testing.T) {
	t.Parallel()

	for _, name := range mirrorArchiveNames() {
		for _, invalid := range []string{"missing", "empty", "malformed", "symlink"} {
			t.Run(name+"/"+invalid, func(t *testing.T) {
				t.Parallel()
				directory := mirrorArchiveFixture(t)

				switch invalid {
				case "missing":
					require.NoError(t, directory.Remove(name))
				case "empty":
					require.NoError(t, directory.WriteFile(name, nil, 0o600))
				case "malformed":
					require.NoError(t, directory.WriteFile(name, []byte("not an archive"), 0o600))
				case "symlink":
					replaceMirrorArchiveWithSymlink(t, directory, name)
				}

				output, err := runMirrorCacheCompleteness(t, directory)
				require.NoError(t, err, "invalid cached inputs must enter repair: %s", output)

				outputs, readErr := directory.ReadFile("outputs")
				require.NoError(t, readErr)
				assert.Equal(t,
					"complete=false\nrepair-key=mirror-fixture-repair-503-2\n", string(outputs))
			})
		}
	}
}

func TestMirrorRestoredCacheKeepsValidArchives(t *testing.T) {
	t.Parallel()
	directory := mirrorArchiveFixture(t)
	output, err := runMirrorCacheCompleteness(t, directory)
	require.NoError(t, err, output)
	outputs, err := directory.ReadFile("outputs")
	require.NoError(t, err)
	assert.Equal(t, "complete=true\n", string(outputs))

	_, err = directory.Stat("SHA256SUMS")
	assert.ErrorIs(t, err, os.ErrNotExist, "checking a restored cache must not reseal it")
}

func TestMirrorRestoredCacheChecksConsumerPull(t *testing.T) {
	t.Parallel()
	command := exec.CommandContext(
		t.Context(),
		"bash",
		"../../.github/actions/warm-mirror-cache/cache-validation.test.sh",
	)
	output, err := command.CombinedOutput()
	require.NoError(
		t,
		err,
		"the restored-cache fixture must reach the failed consumer pull: %s",
		output,
	)
}

func TestMirrorHelperImagePullIsRetriedAndNamed(t *testing.T) {
	t.Parallel()
	command := exec.CommandContext(
		t.Context(),
		"bash",
		"../../.github/actions/warm-mirror-cache/pull-helper-image.test.sh",
	)
	output, err := command.CombinedOutput()
	require.NoError(
		t,
		err,
		"the helper image pull must retry and name its own failure: %s",
		output,
	)
}

// assertHelperPullAttempts requires three attempts on each helper source and no other source.
func assertHelperPullAttempts(t *testing.T, recorded string) {
	t.Helper()

	assert.Equal(t, 3, strings.Count(recorded, "pull --quiet mirror.gcr.io/"),
		"the pull must stop after three attempts")
	assert.Equal(t, 3, strings.Count(recorded, "pull --quiet public.ecr.aws/"),
		"the recovery must stop after three attempts")
	assert.Equal(t, 6, strings.Count(recorded, "pull --quiet "),
		"no other source may be tried")
}

func TestMirrorWarmStopsBeforeExportWithoutHelperImage(t *testing.T) {
	t.Parallel()
	action := readCompositeAction(t, ".github/actions/warm-mirror-cache/action.yaml")
	steps := action.Runs.Steps
	prepullIndex := harnessStepIndex(t, steps, "📥 Pre-pull mirror helper image")
	prepull := steps[prepullIndex]
	// A composite action stops at its first failed step, so an unconditional
	// step that precedes both helper users keeps them from running at all.
	assert.Empty(t, prepull.If, "the helper pull must not be skippable")
	assert.False(t, prepull.ContinueOnError, "a failed helper pull must stop the action")
	assert.Less(t, prepullIndex, harnessStepIndex(t, steps, "🔍 Check if cache is complete"))
	assert.Less(t, prepullIndex, harnessStepIndex(t, steps, "💾 Export mirror volumes"))

	directory := mirrorArchiveFixture(t)
	before, err := directory.ReadFile("docker.io.tar")
	require.NoError(t, err)

	bin := t.TempDir()
	calls := filepath.Join(bin, "docker-calls")
	writeExecutableStub(t, filepath.Join(bin, "docker"), `#!/bin/sh
printf '%s\n' "$*" >>"$DOCKER_CALLS"
exit 1
`)
	writeExecutableStub(t, filepath.Join(bin, "sleep"), "#!/bin/sh\nexit 0\n")

	actionPath, err := filepath.Abs("../../.github/actions/warm-mirror-cache")
	require.NoError(t, err)

	command := exec.CommandContext(t.Context(), "bash", "-e", "-o", "pipefail")
	command.Stdin = strings.NewReader(prepull.Run)

	command.Env = append(os.Environ(), "GITHUB_ACTION_PATH="+actionPath, "DOCKER_CALLS="+calls,
		"PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	output, err := command.CombinedOutput()
	require.Error(t, err, "an unavailable helper image must fail the step: %s", output)
	assert.Contains(t, string(output), "Failed to pull the mirror helper image")

	recorded, err := os.ReadFile(calls) //nolint:gosec // G304: fixture path created by this test
	require.NoError(t, err)
	assertHelperPullAttempts(t, string(recorded))
	assert.NotContains(
		t,
		string(recorded),
		"run ",
		"no helper container may start without its image",
	)

	after, err := directory.ReadFile("docker.io.tar")
	require.NoError(t, err)
	assert.Equal(t, before, after, "the restored archives must be left untouched")
}

func TestMirrorRegenerationReplacesRejectedSymlinks(t *testing.T) {
	t.Parallel()
	action := readCompositeAction(t, ".github/actions/warm-mirror-cache/action.yaml")
	export := findHarnessStep(t, action.Runs.Steps, "💾 Export mirror volumes")
	seal := findHarnessStep(t, action.Runs.Steps, "🔍 Verify all mirror volumes exported")
	assert.Equal(t, "steps.check-cache.outputs.complete != 'true'", export.If)

	actionPath, err := filepath.Abs(
		filepath.Join("..", "..", ".github", "actions", "warm-mirror-cache"),
	)
	require.NoError(t, err)

	for _, name := range mirrorArchiveNames() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			directory := mirrorArchiveFixture(t)
			valid := mirrorArchiveFixture(t)

			replaceMirrorArchiveWithSymlink(t, directory, name)
			bin := t.TempDir()
			writeExecutableStub(t, filepath.Join(bin, "docker"), `#!/bin/bash
set -euo pipefail
while [ "$#" -gt 0 ]; do
  if [ "$1" = tar ]; then
    [ "$2" = -cf ] || exit 1
    name=${3#/backup/}
    cp "$FIXTURE_VALID_TAR" "$FIXTURE_MIRROR_DIR/$name"
    exit 0
  fi
  shift
done
exit 1
`)
			command := exec.CommandContext(t.Context(), "bash", "-e", "-o", "pipefail")
			command.Stdin = strings.NewReader(strings.ReplaceAll(
				export.Run+"\n"+seal.Run, "/tmp/mirror-cache", `"$FIXTURE_MIRROR_DIR"`,
			))

			command.Env = append(os.Environ(), "GITHUB_ACTION_PATH="+actionPath,
				"CACHE_KEY=mirror-repaired", "FIXTURE_MIRROR_DIR="+directory.Name(),
				"FIXTURE_VALID_TAR="+filepath.Join(valid.Name(), "docker.io.tar"),
				"PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			output, runErr := command.CombinedOutput()
			require.NoError(t, runErr, "regenerated archives must seal successfully: %s", output)

			repaired, openErr := os.OpenRoot(directory.Name())
			require.NoError(t, openErr)
			t.Cleanup(func() { require.NoError(t, repaired.Close()) })

			for _, archive := range mirrorArchiveNames() {
				info, statErr := repaired.Lstat(archive)
				require.NoError(t, statErr)
				assert.True(t, info.Mode().IsRegular(), "%s must be a new regular archive", archive)
			}

			key, readErr := repaired.ReadFile("cache-key")
			require.NoError(t, readErr)
			assert.Equal(t, "mirror-repaired\n", string(key))
		})
	}
}

func TestMirrorProducerRejectsIncompleteArtifact(t *testing.T) {
	t.Parallel()

	for _, invalid := range []string{"missing", "empty", "malformed"} {
		t.Run(invalid, func(t *testing.T) {
			t.Parallel()
			directory := mirrorArchiveFixture(t)

			switch invalid {
			case "missing":
				require.NoError(t, directory.Remove("quay.io.tar"))
			case "empty":
				require.NoError(t, directory.WriteFile("quay.io.tar", nil, 0o600))
			case "malformed":
				require.NoError(
					t,
					directory.WriteFile("quay.io.tar", []byte("not an archive"), 0o600),
				)
			}

			output, err := runMirrorProducerValidation(t, directory)
			require.Error(
				t,
				err,
				"partial or corrupt mirror artifacts must not reach consumers: %s",
				output,
			)

			_, statErr := directory.Stat("SHA256SUMS")
			assert.ErrorIs(
				t,
				statErr,
				os.ErrNotExist,
				"failed validation must not publish a manifest",
			)
		})
	}
}

func TestMirrorProducerSealsCompleteArtifact(t *testing.T) {
	t.Parallel()
	directory := mirrorArchiveFixture(t)
	output, err := runMirrorProducerValidation(t, directory)
	require.NoError(t, err, output)
	key, err := directory.ReadFile("cache-key")
	require.NoError(t, err, "validated artifact must carry its exact producer key")
	assert.Equal(t, "mirror-fixture\n", string(key))

	manifest, err := directory.ReadFile("SHA256SUMS")
	require.NoError(t, err)
	assert.Equal(t, expectedMirrorManifest(t, directory), string(manifest))
}

// expectedMirrorManifest computes the archive identity independently of shell tools.
func expectedMirrorManifest(t *testing.T, directory *os.Root) string {
	t.Helper()

	var manifest strings.Builder

	for _, name := range append(mirrorArchiveNames(), "cache-key") {
		contents, err := directory.ReadFile(name)
		require.NoError(t, err)
		fmt.Fprintf(&manifest, "%x  %s\n", sha256.Sum256(contents), name)
	}

	return manifest.String()
}

func sealedMirrorFixture(t *testing.T) *os.Root {
	t.Helper()
	directory := mirrorArchiveFixture(t)
	require.NoError(t, directory.WriteFile("cache-key", []byte("mirror-fixture\n"), 0o600))
	require.NoError(t, directory.WriteFile(
		"SHA256SUMS", []byte(expectedMirrorManifest(t, directory)), 0o600,
	))

	return directory
}

// runMirrorArtifact executes the tracked sealing script with an optional restricted PATH.
func runMirrorArtifact(t *testing.T, directory *os.Root, mode, path string) (string, error) {
	t.Helper()

	const parameters = `set -- "$FIXTURE_MIRROR_MODE" "$FIXTURE_MIRROR_DIR" mirror-fixture` + "\n"

	script := readRepoFile(t, ".github/actions/warm-mirror-cache/mirror-artifact.sh")
	command := exec.CommandContext(t.Context(), "bash", "-e", "-o", "pipefail")
	command.Stdin = strings.NewReader(parameters + string(script))

	command.Env = append(os.Environ(),
		"FIXTURE_MIRROR_MODE="+mode, "FIXTURE_MIRROR_DIR="+directory.Name())

	if path != "" {
		command.Env = append(command.Env, "PATH="+path)
	}

	output, err := command.CombinedOutput()

	return string(output), err
}

func TestMirrorArtifactWorksWithoutGNUChecksumTool(t *testing.T) {
	t.Parallel()
	directory := mirrorArchiveFixture(t)
	bin := t.TempDir()

	for _, name := range []string{"tar", "cat", "rm", "shasum"} {
		tool, err := exec.LookPath(name)
		require.NoError(t, err)
		require.NoError(t, os.Symlink(tool, filepath.Join(bin, name)))
	}

	output, err := runMirrorArtifact(t, directory, "prepare", bin)
	require.NoError(t, err, output)
	manifest, err := directory.ReadFile("SHA256SUMS")
	require.NoError(t, err)
	assert.Equal(t, expectedMirrorManifest(t, directory), string(manifest))
	output, err = runMirrorArtifact(t, directory, "verify", bin)
	require.NoError(t, err, output)
}

func TestMirrorSealingReplacesRestoredMetadataSymlinks(t *testing.T) {
	t.Parallel()

	for _, metadata := range []string{"cache-key", "SHA256SUMS"} {
		t.Run(metadata, func(t *testing.T) {
			t.Parallel()
			directory := mirrorArchiveFixture(t)
			target, err := os.OpenRoot(t.TempDir())
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, target.Close()) })
			require.NoError(
				t,
				target.WriteFile("untouched", []byte("outside archive directory"), 0o600),
			)
			require.NoError(
				t,
				directory.Symlink(filepath.Join(target.Name(), "untouched"), metadata),
			)

			output, err := runMirrorArtifact(t, directory, "prepare", "")
			require.NoError(t, err, output)
			contents, err := target.ReadFile("untouched")
			require.NoError(t, err)
			assert.Equal(t, "outside archive directory", string(contents))

			info, err := directory.Lstat(metadata)
			require.NoError(t, err)
			assert.True(t, info.Mode().IsRegular(), "sealing must replace restored metadata")
			output, err = runMirrorArtifact(t, directory, "verify", "")
			require.NoError(t, err, output)
		})
	}
}

func runMirrorConsumerValidation(t *testing.T, directory *os.Root, key string) (string, error) {
	t.Helper()
	action := readCompositeAction(t, ".github/actions/restore-mirror-cache/action.yaml")
	step := findHarnessStep(t, action.Runs.Steps, "🔍 Verify producer mirror artifact")
	actionPath, err := filepath.Abs(
		filepath.Join("..", "..", ".github", "actions", "restore-mirror-cache"),
	)
	require.NoError(t, err)
	command := exec.CommandContext(t.Context(), "bash", "-e", "-o", "pipefail")
	command.Stdin = strings.NewReader(
		strings.ReplaceAll(step.Run, "/tmp/mirror-cache", `"$FIXTURE_MIRROR_DIR"`),
	)

	command.Env = append(
		os.Environ(),
		"GITHUB_ACTION_PATH="+actionPath,
		"CACHE_KEY="+key,
		"FIXTURE_MIRROR_DIR="+directory.Name(),
		"GITHUB_OUTPUT="+filepath.Join(directory.Name(), "outputs"),
	)
	output, err := command.CombinedOutput()

	return string(output), err
}

func TestMirrorConsumerAcceptsSealedProducerArtifact(t *testing.T) {
	t.Parallel()
	directory := sealedMirrorFixture(t)
	output, err := runMirrorConsumerValidation(t, directory, "mirror-fixture")
	require.NoError(t, err, output)
	assert.Contains(t, output, "Validated all five mirror archives")

	outputs, err := directory.ReadFile("outputs")
	require.NoError(t, err)
	assert.Equal(t, "cache-hit=true\n", string(outputs))
}

func TestMirrorConsumerRejectsChangedOrUnboundArtifact(t *testing.T) {
	t.Parallel()

	for _, invalid := range []string{"wrong-key", "changed-archive", "partial-manifest", "missing-metadata"} {
		t.Run(invalid, func(t *testing.T) {
			t.Parallel()
			directory := sealedMirrorFixture(t)
			key := "mirror-fixture"
			want := "checksum mismatch"

			switch invalid {
			case "wrong-key":
				key = "another-producer"
				want = "producer key"
			case "changed-archive":
				contents, err := directory.ReadFile("quay.io.tar")
				require.NoError(t, err)

				contents[512] = 'X' // Valid tar with different image content.
				require.NoError(t, directory.WriteFile("quay.io.tar", contents, 0o600))
			case "partial-manifest":
				contents, err := directory.ReadFile("SHA256SUMS")
				require.NoError(t, err)

				first, _, _ := strings.Cut(string(contents), "\n")
				require.NoError(t, directory.WriteFile("SHA256SUMS", []byte(first+"\n"), 0o600))
			case "missing-metadata":
				require.NoError(t, directory.Remove("SHA256SUMS"))

				want = "Missing mirror artifact metadata"
			}

			output, err := runMirrorConsumerValidation(t, directory, key)
			require.Error(t, err, output)
			assert.Contains(t, output, want)
			assert.NotContains(t, output, "Validated all five mirror archives")
		})
	}
}

// The archives travel in four artifacts so that they download at the same time. Together they must
// hold every archive and its checksums, and the output must name each of them.
func TestMirrorProducerPublishesEveryArchiveOnce(t *testing.T) {
	t.Parallel()

	job := readCIWorkflow(t, ".github/workflows/ci.yaml").Jobs["warm-mirror-cache"]

	var published, groups, wantIDs []string

	for _, step := range job.Steps {
		if !strings.HasPrefix(step.Name, "📤 Publish validated mirror archives") {
			continue
		}

		wantIDs = append(wantIDs, "steps."+step.ID+".outputs.artifact-id")

		files := strings.Fields(strings.ReplaceAll(
			stringValue(step.With["path"]), "${{ steps.warm.outputs.archive-path }}/", "",
		))
		published = append(published, files...)
		groups = append(groups, "\t\""+strings.Join(files, " ")+"\"\n")
	}

	assert.ElementsMatch(t, append(mirrorArchiveNames(), "cache-key", "SHA256SUMS"), published)
	assert.Equal(t,
		"${{ format('{0},{1},{2},{3}', "+strings.Join(wantIDs, ", ")+") }}",
		job.Outputs["artifact-ids"],
	)

	// A retry finds the files of each ID by its place in the list.
	retry := readRepoFile(t, ".github/actions/restore-mirror-cache/remaining-artifacts.sh")
	assert.Contains(t, string(retry), "artifacts=(\n"+strings.Join(groups, "")+")\n")
}

// Each host loads only the node images that it can use. A failed download must not hide behind the
// fallback that pulls from the registries, so the choice is made here and not in the action.
func TestDockerTestsDownloadOnlyTheirOwnNodeImages(t *testing.T) {
	t.Parallel()

	restore := findHarnessStep(t,
		readCIWorkflow(t, ".github/workflows/ci.yaml").Jobs["system-test-docker"].Steps,
		"📥 Restore Mirror Cache")
	assert.Equal(t,
		"${{ matrix.distribution == 'KWOK' "+
			"&& needs.warm-mirror-cache.outputs.kwok-images-artifact-id "+
			"|| matrix.distribution != 'KWOK' "+
			"&& needs.warm-mirror-cache.outputs.distribution-images-artifact-id || '' }}",
		restore.With["node-images-artifact-id"])

	for _, action := range []string{"warm-mirror-cache", "restore-mirror-cache"} {
		assert.NotRegexp(t, `path: /tmp/(kwok-cache|dist-node-cache)`,
			string(readRepoFile(t, ".github/actions/"+action+"/action.yaml")),
			"a cache per pull request evicts the shared Go caches")
	}
}

// A later try in the same job downloads only the files that did not arrive whole.
func TestMirrorRetryDownloadsOnlyWhatIsMissing(t *testing.T) {
	t.Parallel()

	action := readCompositeAction(t, ".github/actions/restore-mirror-cache/action.yaml")
	step := findHarnessStep(t, action.Runs.Steps, "♻️ Keep mirror files from an earlier try")
	download := findHarnessStep(t, action.Runs.Steps, "📥 Download validated mirror artifact")
	assert.Equal(t, "steps."+step.ID+".outputs.remaining != ''", download.If)
	assert.Equal(t, "${{ steps."+step.ID+".outputs.remaining }}", download.With["artifact-ids"])

	// Kept files still pass the ordinary check before they are used.
	verify := findHarnessStep(t, action.Runs.Steps, "🔍 Verify producer mirror artifact")
	assert.Equal(t, "inputs.artifact-ids != ''", verify.If)

	for _, testCase := range []struct {
		name, key, remaining string
		change               func(*testing.T, *os.Root)
	}{
		{name: "everything arrived", change: withoutMirrorFiles()},
		{name: "one file stuck", remaining: "56", change: withoutMirrorFiles("quay.io.tar")},
		{name: "one file cut off", remaining: "34", change: withCutOffMirrorFile("ghcr.io.tar")},
		{name: "a file of the shared artifact", remaining: "78", change: withoutMirrorFiles("registry.k8s.io.tar")},
		{
			name: "checksums stuck", remaining: "78",
			change: withoutMirrorFiles("SHA256SUMS", "cache-key"),
		},
		{
			name: "checksums stuck and a file cut off", remaining: "12,78",
			change: func(t *testing.T, directory *os.Root) {
				t.Helper()
				withoutMirrorFiles("SHA256SUMS", "cache-key")(t, directory)
				withCutOffMirrorFile("docker.io.tar")(t, directory)
			},
		},
		{name: "another producer", key: "another-producer", remaining: "12,34,56,78", change: withoutMirrorFiles()},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			directory := sealedMirrorFixture(t)
			testCase.change(t, directory)

			key := testCase.key
			if key == "" {
				key = "mirror-fixture"
			}

			assert.Equal(t, "remaining="+testCase.remaining+"\n",
				runMirrorRetryPlan(t, step.Run, directory.Name(), key))
		})
	}

	t.Run("first try", func(t *testing.T) {
		t.Parallel()
		assert.Equal(t, "remaining=12,34,56,78\n",
			runMirrorRetryPlan(t, step.Run, filepath.Join(t.TempDir(), "absent"), "mirror-fixture"))
	})
}

// withoutMirrorFiles removes files that never arrived.
func withoutMirrorFiles(names ...string) func(*testing.T, *os.Root) {
	return func(t *testing.T, directory *os.Root) {
		t.Helper()

		for _, name := range names {
			require.NoError(t, directory.Remove(name))
		}
	}
}

// withCutOffMirrorFile keeps only the start of a file whose download was stopped.
func withCutOffMirrorFile(name string) func(*testing.T, *os.Root) {
	return func(t *testing.T, directory *os.Root) {
		t.Helper()

		contents, err := directory.ReadFile(name)
		require.NoError(t, err)
		require.NoError(t, directory.WriteFile(name, contents[:100], 0o600))
	}
}

// runMirrorRetryPlan runs the step that decides what to download and returns its outputs.
func runMirrorRetryPlan(t *testing.T, script, directory, key string) string {
	t.Helper()

	actionPath, err := filepath.Abs("../../.github/actions/restore-mirror-cache")
	require.NoError(t, err)

	results, err := os.OpenRoot(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, results.Close()) })
	require.NoError(t, results.WriteFile("outputs", nil, 0o600))

	command := exec.CommandContext(t.Context(), "bash", "-e", "-o", "pipefail")
	command.Stdin = strings.NewReader(
		strings.ReplaceAll(script, "/tmp/mirror-cache", `"$FIXTURE_MIRROR_DIR"`),
	)

	command.Env = append(
		os.Environ(),
		"GITHUB_ACTION_PATH="+actionPath,
		"ARTIFACT_IDS=12,34,56,78",
		"CACHE_KEY="+key,
		"FIXTURE_MIRROR_DIR="+directory,
		"GITHUB_OUTPUT="+filepath.Join(results.Name(), "outputs"),
	)
	output, err := command.CombinedOutput()
	require.NoError(t, err, "%s", output)

	written, err := results.ReadFile("outputs")
	require.NoError(t, err)

	return string(written)
}

func TestMirrorArtifactIdentityGuardsDownload(t *testing.T) {
	t.Parallel()
	action := readCompositeAction(t, ".github/actions/restore-mirror-cache/action.yaml")

	step := findHarnessStep(t, action.Runs.Steps, "🔍 Require producer artifact")
	for _, testCase := range []struct {
		name, ids, key, required string
		wantError                bool
	}{
		{name: "consumer-only-rerun", ids: "12,34,56,78", key: "mirror-fixture", required: "true"},
		{name: "standalone-cache", required: "false"},
		{name: "missing-producer", key: "mirror-fixture", required: "true", wantError: true},
		{name: "too-few-artifacts", ids: "12,34,56", key: "mirror-fixture", required: "true", wantError: true},
		{name: "too-many-artifacts", ids: "12,34,56,78,90", key: "mirror-fixture", required: "true", wantError: true},
		{name: "unpublished-artifact", ids: "12,,56,78", key: "mirror-fixture", required: "true", wantError: true},
		{name: "invalid-artifact", ids: "garbage", key: "mirror-fixture", required: "true", wantError: true},
		{name: "missing-key", ids: "12,34,56,78", required: "true", wantError: true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			command := exec.CommandContext(t.Context(), "bash", "-e", "-o", "pipefail")
			command.Stdin = strings.NewReader(step.Run)

			command.Env = append(os.Environ(), "ARTIFACT_IDS="+testCase.ids,
				"CACHE_KEY="+testCase.key, "REQUIRE_ARTIFACT="+testCase.required)

			output, err := command.CombinedOutput()
			if testCase.wantError {
				require.Error(t, err, string(output))
				assert.Contains(t, string(output), "four exact producer artifact IDs")
			} else {
				require.NoError(t, err, string(output))
			}
		})
	}
}

func runMirrorVolumeImport(t *testing.T, registry, stage, artifact string) (string, error) {
	t.Helper()
	action := readCompositeAction(t, ".github/actions/restore-mirror-cache/action.yaml")
	step := findHarnessStep(t, action.Runs.Steps, "📦 Import mirror volumes")
	require.Equal(t, "${{ inputs.artifact-ids }}", step.Env["ARTIFACT_IDS"])
	directory := mirrorArchiveFixture(t)
	bin := t.TempDir()
	writeExecutableStub(t, filepath.Join(bin, "docker"), `#!/bin/bash
set -euo pipefail
if [[ "$FAIL_STAGE" == helper && ( "$1" == image || "$1" == pull ) ]]; then
  exit 99
fi
if [[ "$1" == volume && "$2" == create && "$3" == "$FAIL_REGISTRY" && "$FAIL_STAGE" == create ]]; then
  exit 99
fi
if [[ "$1" == run && "$FAIL_STAGE" == import ]]; then
  for argument in "$@"; do
    [[ "$argument" != "$FAIL_REGISTRY:/volume" ]] || exit 99
  done
fi
exit 0
`)
	writeExecutableStub(t, filepath.Join(bin, "sleep"), "#!/bin/sh\nexit 0\n")

	actionPath, err := filepath.Abs("../../.github/actions/restore-mirror-cache")
	require.NoError(t, err)

	command := exec.CommandContext(t.Context(), "bash", "-e", "-o", "pipefail")
	command.Stdin = strings.NewReader(
		strings.ReplaceAll(step.Run, "/tmp/mirror-cache", `"$FIXTURE_MIRROR_DIR"`),
	)

	command.Env = append(os.Environ(), "FAIL_REGISTRY="+registry, "FAIL_STAGE="+stage,
		"ARTIFACT_IDS="+artifact,
		"FIXTURE_MIRROR_DIR="+directory.Name(),
		"GITHUB_ACTION_PATH="+actionPath,
		"PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	output, err := command.CombinedOutput()

	return string(output), err
}

func TestMirrorConsumerStopsOnFailedVolumeImport(t *testing.T) {
	t.Parallel()

	for _, registry := range []string{"docker.io", "ghcr.io", "quay.io", "registry.k8s.io", "ecr-public.aws.com"} {
		for _, stage := range []string{"create", "import"} {
			t.Run(registry+"/"+stage, func(t *testing.T) {
				t.Parallel()
				output, err := runMirrorVolumeImport(t, registry, stage, "123456")
				require.Error(t, err,
					"a failed mirror restore must stop before cluster creation: %s", output)
				assert.NotContains(t, output, "✅ Restored "+registry+" mirror cache")
			})
		}
	}
}

func TestMirrorConsumerNamesUnavailableHelperImage(t *testing.T) {
	t.Parallel()

	for _, artifact := range []string{"123456", ""} {
		t.Run("artifact="+artifact, func(t *testing.T) {
			t.Parallel()
			output, err := runMirrorVolumeImport(t, "", "helper", artifact)
			require.Error(t, err, "an unavailable helper image must stop the restore: %s", output)
			assert.Contains(
				t,
				output,
				"Failed to pull the mirror helper image mirror.gcr.io/library/busybox:1.37 after 3 attempts",
			)
			assert.NotContains(t, output, "Failed to import",
				"a helper image failure is not a mirror import failure")
			assert.NotContains(
				t,
				output,
				"✅ Restored",
				"no mirror may be imported without the helper image",
			)
		})
	}
}

func TestMirrorConsumerImportsAllVolumes(t *testing.T) {
	t.Parallel()
	output, err := runMirrorVolumeImport(t, "", "", "123456")
	require.NoError(t, err, output)

	for _, registry := range []string{"docker.io", "ghcr.io", "quay.io", "registry.k8s.io", "ecr-public.aws.com"} {
		assert.Contains(t, output, "✅ Restored "+registry+" mirror cache")
	}
}

func TestStandaloneMirrorConsumerRetainsLivePullFallback(t *testing.T) {
	t.Parallel()

	for _, registry := range []string{"docker.io", "ghcr.io", "quay.io", "registry.k8s.io"} {
		for _, stage := range []string{"create", "import"} {
			t.Run(registry+"/"+stage, func(t *testing.T) {
				t.Parallel()
				output, err := runMirrorVolumeImport(t, registry, stage, "")
				require.NoError(t, err,
					"standalone cache callers retain their live-pull fallback: %s", output)
				assert.NotContains(t, output, "✅ Restored "+registry+" mirror cache")
				assert.Contains(t, output, "✅ Restored ecr-public.aws.com mirror cache")
			})
		}
	}
}

// Ordinary runs may continue without a node image. The trial may not: it has to prove that
// each one can be prepared without the stored login.
func TestColdMirrorRunRequiresEveryNodeImage(t *testing.T) {
	t.Parallel()

	action := readCompositeAction(t, ".github/actions/warm-mirror-cache/action.yaml")
	step := findHarnessStep(t, action.Runs.Steps, "🔍 Require every node image in a cold run")

	assert.Equal(
		t,
		"inputs.cold-run == 'true' && (steps.save-kwok-images.outputs.saved != 'true' || "+
			"steps.save-distribution-images.outputs.saved != 'true')",
		step.If,
	)
	assert.Contains(t, step.Run, "exit 1")
}

// A first attempt that may fail must have a second one that may not, with the same action and input.
// Otherwise a test would start without its files.
func TestSystemTestRetriesEachDownloadThatMayFail(t *testing.T) {
	t.Parallel()

	steps := readCIWorkflow(t, ".github/workflows/ci.yaml").Jobs["system-test-docker"].Steps

	var retried []string

	for number, first := range steps {
		if !strings.HasPrefix(first.Name, "📥 ") || !first.ContinueOnError {
			continue
		}

		require.Less(t, number+1, len(steps), first.Name)
		again := steps[number+1]

		assert.Equal(t, "🔁 "+strings.TrimPrefix(first.Name, "📥 ")+" again", again.Name)
		assert.Equal(t, "steps."+first.ID+".outcome == 'failure'", again.If)
		assert.Equal(t, first.Uses, again.Uses)
		assert.Equal(t, first.With, again.With)
		assert.Positive(t, first.TimeoutMinutes, first.Name)

		// A second try that may fail as well needs a last one that may not.
		last := again
		if again.ContinueOnError {
			assert.Positive(t, again.TimeoutMinutes, again.Name)
			require.Less(t, number+2, len(steps), again.Name)

			last = steps[number+2]
			assert.Equal(t, "steps."+again.ID+".outcome == 'failure'", last.If)
			assert.Equal(t, first.Uses, last.Uses)
			assert.Equal(t, first.With, last.With)
		}

		assert.False(t, last.ContinueOnError, last.Name)

		retried = append(retried, first.Name)
	}

	assert.Equal(t, []string{
		"📥 Restore KSail binary", "📥 Download Calico migration baseline", "📥 Restore Mirror Cache",
	}, retried)
}
