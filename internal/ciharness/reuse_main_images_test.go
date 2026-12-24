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

const (
	mergedCommit = "1111111111111111111111111111111111111111"
	queuedCommit = "2222222222222222222222222222222222222222"
	queueBranch  = "gh-readonly-queue/main/pr-1-3333"
	mirrorKey    = "mirror-cache-v1-m7-0123456789ab-Linux-X64"
)

// ghArtifactStub answers the calls of download-main-artifact.sh. Artifact 1 is the newest and is
// described by the RUN_ variables. Artifact 2 is older and exists only with OLDER=true: it comes
// from a merge queue run whose commit became main. Each archive holds a file with its number.
const ghArtifactStub = `#!/usr/bin/env bash
set -euo pipefail
artifact() {
	printf '{"id":%s,"expired":false,"created_at":"%s","workflow_run":{"id":%s,"head_branch":"%s",' \
		"$1" "$2" "$1" "$3"
	printf '"head_sha":"%s","repository_id":7,"head_repository_id":%s}}' "$4" "$5"
}
case "$2" in
*/actions/artifacts\?name=images\&*)
	json="$(artifact 1 2026-12-02T00:00:00Z "$RUN_BRANCH" "$RUN_COMMIT" "$RUN_REPOSITORY")"
	if [[ "$OLDER" == true ]]; then
		json="$(artifact 2 2026-12-01T00:00:00Z "$QUEUE_BRANCH" "$MERGED" 7),$json"
	fi
	json="{\"artifacts\":[$json]}"
	;;
*/actions/runs/1) json="{\"event\":\"$RUN_EVENT\"}" ;;
*/actions/runs/2) json='{"event":"merge_group"}' ;;
*"/compare/main...$MERGED") json='{"status":"behind"}' ;;
*/compare/main...*) json='{"status":"ahead"}' ;;
*/artifacts/[12]/zip)
	number="${2%/zip}"
	cd "$(mktemp -d "$RUNNER_TEMP/zip.XXXXXX")"
	printf '%s' "${number##*/}" >number
	zip -q - number
	exit 0
	;;
*) exit 8 ;;
esac
jq -r "$4" <<<"$json"
`

// Only code that is on main may provide files to other runs.
func TestMainArtifactComesOnlyFromCodeOnMain(t *testing.T) {
	t.Parallel()

	script, err := filepath.Abs("../../.github/scripts/download-main-artifact.sh")
	require.NoError(t, err)

	for _, test := range []struct {
		name, branch, event, commit, repository, older, want string
	}{
		{"push to main", "main", "push", mergedCommit, "7", "false", "1"},
		{"merged queue run", queueBranch, "merge_group", mergedCommit, "7", "false", "1"},
		{"queued commit", queueBranch, "merge_group", queuedCommit, "7", "false", ""},
		{"older one behind a queued commit", queueBranch, "merge_group", queuedCommit, "7", "true", "2"},
		{"pull request", "feature", "pull_request", mergedCommit, "7", "false", ""},
		{"pull request from a branch called main", "main", "pull_request", mergedCommit, "7", "false", ""},
		{"push to a queue branch name", queueBranch, "push", mergedCommit, "7", "false", ""},
		{"queue of another branch", "gh-readonly-queue/other/pr-1", "merge_group", mergedCommit, "7", "false", ""},
		{"fork", "main", "push", mergedCommit, "8", "false", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			bin, target := t.TempDir(), filepath.Join(t.TempDir(), "target")
			writeExecutableStub(t, filepath.Join(bin, "gh"), ghArtifactStub)
			writeExecutableStub(t, filepath.Join(bin, "timeout"), "#!/bin/sh\nshift\nexec \"$@\"\n")

			//nolint:gosec // G204: a repository script with fixed arguments
			command := exec.CommandContext(t.Context(), "bash", script, "images", target)
			command.Env = append(
				os.Environ(),
				"PATH="+bin+string(
					os.PathListSeparator,
				)+os.Getenv(
					"PATH",
				),
				"RUNNER_TEMP="+t.TempDir(),
				"GITHUB_REPOSITORY=owner/name",
				"RUN_BRANCH="+test.branch,
				"RUN_EVENT="+test.event,
				"RUN_COMMIT="+test.commit,
				"RUN_REPOSITORY="+test.repository,
				"OLDER="+test.older,
				"MERGED="+mergedCommit,
				"QUEUE_BRANCH="+queueBranch,
			)
			output, err := command.CombinedOutput()

			if test.want == "" {
				require.Error(t, err, "%s", output)
				assert.NoDirExists(t, target)

				return
			}

			require.NoError(t, err, "%s", output)

			//nolint:gosec // G304: a file that this test created
			number, err := os.ReadFile(filepath.Join(target, "number"))
			require.NoError(t, err)
			assert.Equal(t, test.want, string(number))
		})
	}
}

// mainImagesStub stands in for download-main-artifact.sh and copies from a complete set.
const mainImagesStub = `#!/usr/bin/env bash
set -euo pipefail
[[ "$1" == *-main-fixture && "$1" != "$MISSING-main-fixture" ]] || exit 1
mkdir -p "$2"
case "$1" in
mirror-cache-docker-*) files=(docker.io.tar) ;;
mirror-cache-ghcr-*) files=(ghcr.io.tar) ;;
mirror-cache-quay-*) files=(quay.io.tar) ;;
mirror-cache-other-*) files=(registry.k8s.io.tar ecr-public.aws.com.tar cache-key SHA256SUMS) ;;
kwok-images-*) printf image >"$2/kwok-control-plane.tar"; exit ;;
distribution-images-*)
	for node in k3s kind talos; do printf image >"$2/$node-node.tar"; done
	[[ -z "$DAMAGED" || ! -f "$2/$DAMAGED" ]] || : >"$2/$DAMAGED"
	exit
	;;
esac
for file in "${files[@]}"; do cp "$SOURCE/$file" "$2/"; done
[[ -z "$DAMAGED" || ! -f "$2/$DAMAGED" ]] || printf damaged >>"$2/$DAMAGED"
`

// mainImagesFixture returns a copy of the scripts and a sealed set of mirror archives.
func mainImagesFixture(t *testing.T) (string, string, string) {
	t.Helper()

	root := t.TempDir()
	actions := filepath.Join(root, ".github", "actions", "warm-mirror-cache")
	scripts := filepath.Join(root, ".github", "scripts")

	require.NoError(t, os.MkdirAll(actions, 0o750))
	require.NoError(t, os.MkdirAll(scripts, 0o750))

	for _, name := range []string{"mirror-artifact.sh", "reuse-main-images.sh"} {
		writeExecutableStub(t, filepath.Join(actions, name),
			string(readRepoFile(t, ".github/actions/warm-mirror-cache/"+name)))
	}

	source := mirrorArchiveFixture(t).Name()
	//nolint:gosec // G204: a repository script with fixed arguments
	seal := exec.CommandContext(t.Context(), "bash",
		filepath.Join(actions, "mirror-artifact.sh"), "prepare", source, mirrorKey)
	output, err := seal.CombinedOutput()
	require.NoError(t, err, "%s", output)

	writeExecutableStub(
		t,
		filepath.Join(scripts, "download-main-artifact.sh"),
		mainImagesStub,
	)

	return root, actions, source
}

// An incomplete or damaged set must leave nothing behind, because the pull that follows would
// otherwise find files that it did not make.
func TestReusedMainImagesAreCompleteOrDiscarded(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name, missing, damaged string
		wantError              bool
	}{
		{name: "complete"},
		{name: "missing mirror archive", missing: "mirror-cache-quay", wantError: true},
		{name: "missing node images", missing: "distribution-images", wantError: true},
		{name: "damaged mirror archive", damaged: "ghcr.io.tar", wantError: true},
		{name: "missing node image", damaged: "talos-node.tar", wantError: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			root, actions, source := mainImagesFixture(t)
			prepared := filepath.Join(root, "prepared")
			//nolint:gosec // G204: a repository script with fixed arguments
			command := exec.CommandContext(t.Context(), "bash",
				filepath.Join(actions, "reuse-main-images.sh"), "main-fixture", mirrorKey)
			command.Env = append(os.Environ(), "SOURCE="+source, "MISSING="+test.missing,
				"DAMAGED="+test.damaged, "MIRROR_DIRECTORY="+filepath.Join(prepared, "mirrors"),
				"KWOK_DIRECTORY="+filepath.Join(prepared, "kwok"),
				"NODE_DIRECTORY="+filepath.Join(prepared, "nodes"))
			output, err := command.CombinedOutput()

			left, globErr := filepath.Glob(filepath.Join(prepared, "*"))
			require.NoError(t, globErr)

			if test.wantError {
				require.Error(t, err, "%s", output)
				assert.Empty(t, left)
			} else {
				require.NoError(t, err, "%s", output)
				assert.Len(t, left, 3)
			}
		})
	}
}

// Only a merge queue run that pulled the images itself publishes them for later runs.
func TestOnlyFreshQueueImagesAreShared(t *testing.T) {
	t.Parallel()

	steps := readCompositeAction(t, ".github/actions/warm-mirror-cache/action.yaml").Runs.Steps
	step := findHarnessStep(t, steps, "🏷️ Name the artifacts")

	const (
		shared = "suffix=main-fixture\nretention-days=7\n"
		own    = "suffix=5-1\nretention-days=1\n"
	)

	for _, test := range []struct{ name, event, cold, complete, want string }{
		{"pulled in the queue", "merge_group", "false", "true", shared},
		{"copied or incomplete in the queue", "merge_group", "false", "false", own},
		{"pull request", "pull_request", "false", "true", own},
		{"manual run", "workflow_dispatch", "false", "true", own},
		{"cold run", "merge_group", "true", "true", own},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			outputs := filepath.Join(t.TempDir(), "outputs")
			command := exec.CommandContext(t.Context(), "bash", "-e", "-o", "pipefail")
			command.Stdin = strings.NewReader(step.Run)

			command.Env = append(os.Environ(), "GITHUB_OUTPUT="+outputs, "GITHUB_RUN_ID=5",
				"GITHUB_RUN_ATTEMPT=1", "GITHUB_EVENT_NAME="+test.event, "COLD_RUN="+test.cold,
				"COMPLETE="+test.complete, "SHARED_SUFFIX=main-fixture")
			output, err := command.CombinedOutput()
			require.NoError(t, err, "%s", output)

			//nolint:gosec // G304: a file that this test created
			got, err := os.ReadFile(outputs)
			require.NoError(t, err)
			assert.Equal(t, test.want, string(got))
		})
	}

	assert.Equal(t, "${{ steps.pull-images.outputs.all-mirrored == 'true' "+
		"&& steps.save-kwok-images.outputs.saved == 'true' "+
		"&& steps.save-distribution-images.outputs.saved == 'true' "+
		"&& steps.check-cache.outputs.repair-key == '' }}", step.Env["COMPLETE"],
		"later runs could not use an incomplete set or one with a repair key")

	reuse := findHarnessStep(t, steps, "♻️ Reuse the images from main")
	assert.Equal(t, "inputs.cold-run != 'true'", reuse.If)
	assert.Contains(t, reuse.Env["RECIPE_HASH"], "'.github/actions/warm-mirror-cache/**'",
		"a change to the recipe must be tested and not skipped")

	for _, upload := range readCIWorkflow(t, ".github/workflows/ci.yaml").Jobs["warm-mirror-cache"].Steps {
		if strings.Contains(upload.Uses, "actions/upload-artifact@") {
			assert.Contains(t, upload.With["name"], "-${{ steps.warm.outputs.artifact-suffix }}")
			assert.Equal(t, "${{ steps.warm.outputs.artifact-retention-days }}",
				upload.With["retention-days"])
		}
	}
}
