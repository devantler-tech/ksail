package ciharness_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

const (
	mintAction           = "octo-sts/action@"
	noticeWriterWorkflow = ".github/workflows/commit-go-notices.yaml"
	noticeHeadAdmission  = "Admit the synchronized branch head"
	admittedNoticeHead   = "${{ steps.admit-head.outputs.head }}"
)

// The commit workflow holds the only write token of the notice regeneration (ksail#8334), so it
// must take that token from the broker and treat what its caller hands over as data.
func TestCommitGoNoticesTreatsGeneratedFilesAsData(t *testing.T) {
	t.Parallel()

	commit, found := readCIWorkflow(t, noticeWriterWorkflow).Jobs["commit"]
	require.True(t, found, "called commit job is missing")
	assert.Equal(
		t,
		map[string]string{"contents": "read", "id-token": "write"},
		commit.Permissions,
	)

	token := findHarnessStep(t, commit.Steps, "🔑 Generate GitHub App Token")
	assert.True(t, strings.HasPrefix(token.Uses, mintAction))
	assert.Equal(t, "devantler-tech/ksail", token.With["scope"])
	assert.Equal(t, "regenerate-go-notices", token.With["identity"])
	assert.NotContains(t, token.With, "private-key")

	checkout := findHarnessStep(t, commit.Steps, "📄 Checkout")
	assert.True(t, strings.HasPrefix(checkout.Uses, "actions/checkout@"))

	for _, step := range commit.Steps {
		if strings.HasPrefix(step.Uses, "actions/checkout@") {
			assert.Equal(t, admittedNoticeHead, step.With["ref"])
			assert.Equal(t, false, step.With["persist-credentials"])
			assert.NotContains(t, step.With, "repository")
		}
	}

	// The commit job treats the generated files as data: it must never run the generator, a
	// build or a repository script while the write token exists.
	for _, step := range commit.Steps {
		for _, command := range []string{"make ", "go test", "go run", "go build", "bash ."} {
			assert.NotContainsf(t, step.Run, command,
				"commit step %q must not execute %q", step.Name, command)
		}
	}
}

// The caller supplies the patch and proposes the head used to generate it. GitHub's branch ref
// and commit data control which head the writer may use.
func TestCommitGoNoticesUsesOnlyTheAdmittedHead(t *testing.T) {
	t.Parallel()

	contents := readRepoFile(t, noticeWriterWorkflow)

	var workflow struct {
		On   map[string]any `yaml:"on"`
		Jobs map[string]any `yaml:"jobs"`
	}

	require.NoError(t, yaml.Unmarshal(contents, &workflow))
	assert.Equal(t, map[string]any{
		"workflow_call": map[string]any{
			"inputs": map[string]any{
				"head": map[string]any{
					"description": "The Dependabot branch head used to regenerate the notices.",
					"required":    true,
					"type":        "string",
				},
			},
		},
	}, workflow.On)
	assert.Len(t, workflow.Jobs, 1)

	steps := readCIWorkflow(t, noticeWriterWorkflow).Jobs["commit"].Steps
	require.NotEmpty(t, steps)
	admission := steps[0]
	assert.Equal(t, noticeHeadAdmission, admission.Name)
	assert.Equal(t, "admit-head", admission.ID)
	assert.Empty(t, admission.If)
	assert.False(t, admission.ContinueOnError)
	assert.Len(t, admission.Env, 5)
	assert.Equal(t, "${{ github.token }}", admission.Env["GH_TOKEN"])
	assert.Equal(t, "${{ github.repository }}", admission.Env["REPO"])
	assert.Equal(t, "${{ github.ref_name }}", admission.Env["BRANCH"])
	assert.Equal(t, "${{ github.sha }}", admission.Env["DISPATCH_SHA"])
	assert.Equal(t, "${{ inputs.head }}", admission.Env["HEAD_SHA"])

	commit := findHarnessStep(t, steps, "📤 Commit the regenerated notices")
	assert.Equal(t, "${{ github.ref_name }}", commit.Env["BRANCH"])
	assert.Equal(t, admittedNoticeHead, commit.Env["HEAD_SHA"])
	assert.Equal(t, "${{ github.repository }}", commit.Env["REPO"])
	assert.Contains(t, commit.Run, `[[ "$(git rev-parse HEAD)" == "$HEAD_SHA" ]]`)
	assert.Contains(t, commit.Run, `parent="$HEAD_SHA"`)
	assert.Contains(t, commit.Run, `expectedHeadOid: $oid`)
	assert.Contains(t, commit.Run, `.sha == $sha and .commit.verification.verified == true`)
	assert.Contains(t, commit.Run, "allowed='^(\\.github/go-notice-receipts\\.json|"+
		"notices/go/[a-z0-9-]+/(THIRD_PARTY_NOTICES\\.txt|manifest\\.json))$'\n")
	assert.Equal(t, 1, strings.Count(commit.Run, "allowed="))
}

const (
	noticeDispatchSHA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	noticeMergeSHA    = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	noticeMergeBase   = "cccccccccccccccccccccccccccccccccccccccc"
	noticeCurrentMain = "dddddddddddddddddddddddddddddddddddddddd"
)

type noticeHeadFixture struct {
	name      string
	head      string
	env       []string
	wantCalls string
	wantError string
}

func noticeHeadFixtures() []noticeHeadFixture {
	const (
		branchCall  = "branch\n"
		commitCalls = branchCall + "commit\n"
		mainCalls   = commitCalls + "main\ncompare\n"
		badMerge    = "not a signed synchronization of the dispatched commit"
	)

	return []noticeHeadFixture{
		{name: "unchanged dispatch head", head: noticeDispatchSHA, wantCalls: branchCall},
		{name: "signed merge with main advanced", head: noticeMergeSHA, wantCalls: mainCalls},
		{
			name: "signed merge with main unchanged by the second bot", head: noticeMergeSHA,
			env: []string{
				"FIXTURE_MAIN=" + noticeMergeBase, "FIXTURE_STATUS=identical",
				"FIXTURE_AUTHOR_LOGIN=botantler-2[bot]", "FIXTURE_AUTHOR_ID=296234498",
			},
			wantCalls: mainCalls,
		},
		{
			name: "wrong first parent",
			head: noticeMergeSHA,
			env: []string{
				"FIXTURE_FIRST_PARENT=" + noticeCurrentMain,
			},
			wantCalls: commitCalls,
			wantError: badMerge,
		},
		{
			name: "invalid signature", head: noticeMergeSHA,
			env: []string{"FIXTURE_VERIFIED=false"}, wantCalls: commitCalls, wantError: badMerge,
		},
		{
			name: "foreign bot with a matching login", head: noticeMergeSHA,
			env: []string{"FIXTURE_AUTHOR_ID=42"}, wantCalls: commitCalls, wantError: badMerge,
		},
		{
			name: "foreign signer", head: noticeMergeSHA,
			env: []string{"FIXTURE_COMMITTER_ID=42"}, wantCalls: commitCalls, wantError: badMerge,
		},
		{
			name: "current head mismatch", head: noticeMergeSHA,
			env: []string{"FIXTURE_CURRENT_HEAD=" + noticeDispatchSHA}, wantCalls: branchCall,
			wantError: "branch moved after regeneration",
		},
		{
			name: "merge base diverged from main", head: noticeMergeSHA,
			env: []string{"FIXTURE_STATUS=diverged"}, wantCalls: mainCalls,
			wantError: "synchronization base is not on main",
		},
	}
}

func TestCommitGoNoticesChecksTheSynchronizedHead(t *testing.T) {
	t.Parallel()

	requireTestExecutable(t, "bash")

	jq, err := exec.LookPath("jq")
	require.NoError(t, err, "the admission fixture needs jq")
	bin := t.TempDir()
	require.NoError(t, os.Symlink(jq, filepath.Join(bin, "jq")))
	writeExecutableStub(t, filepath.Join(bin, "gh"), noticeHeadGitHubFixture)
	steps := readCIWorkflow(t, noticeWriterWorkflow).Jobs["commit"].Steps
	admission := findHarnessStep(t, steps, noticeHeadAdmission)

	for _, fixture := range noticeHeadFixtures() {
		t.Run(fixture.name, func(t *testing.T) {
			t.Parallel()
			checkNoticeHeadFixture(t, admission.Run, bin, fixture)
		})
	}
}

func checkNoticeHeadFixture(t *testing.T, script, bin string, fixture noticeHeadFixture) {
	t.Helper()

	directory, err := os.OpenRoot(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, directory.Close()) })
	require.NoError(t, directory.WriteFile("outputs", nil, 0o600))

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	command := exec.CommandContext(ctx, "bash", "-e", "-o", "pipefail")
	command.Dir = directory.Name()
	command.Stdin = strings.NewReader(script)
	command.WaitDelay = time.Second

	command.Env = append([]string{
		"PATH=" + bin,
		"GH_TOKEN=fixture-token",
		"REPO=devantler-tech/ksail",
		"BRANCH=dependabot/go_modules/update",
		"DISPATCH_SHA=" + noticeDispatchSHA,
		"HEAD_SHA=" + fixture.head,
		"FIXTURE_BASE=" + noticeMergeBase,
		"FIXTURE_MAIN=" + noticeCurrentMain,
		"GITHUB_OUTPUT=outputs",
	}, fixture.env...)

	diagnostics, err := command.CombinedOutput()
	require.NoError(t, ctx.Err(), string(diagnostics))

	if fixture.wantError == "" {
		require.NoError(t, err, string(diagnostics))
	} else {
		var exit *exec.ExitError
		require.ErrorAs(t, err, &exit, string(diagnostics))
		assert.Equal(t, 1, exit.ExitCode(), string(diagnostics))
		assert.Contains(t, string(diagnostics), fixture.wantError)
	}

	calls, err := directory.ReadFile("calls")
	require.NoError(t, err, string(diagnostics))
	assert.Equal(t, fixture.wantCalls, string(calls))

	outputs, err := directory.ReadFile("outputs")
	require.NoError(t, err)

	if fixture.wantError == "" {
		assert.Equal(t, "head="+fixture.head+"\n", string(outputs))
	} else {
		assert.Empty(t, outputs)
	}
}

const noticeHeadGitHubFixture = `#!/bin/sh
set -eu

unexpected() {
  printf 'Unexpected gh fixture call: %s\n' "$*" >&2
  exit 99
}

[ "$GH_TOKEN" = fixture-token ] && [ "$#" -ge 2 ] && [ "$1" = api ] || unexpected "$@"
endpoint="$2"
shift 2
filter=''
if [ "$#" -ne 0 ]; then
  [ "$#" -eq 2 ] && [ "$1" = --jq ] || unexpected "$endpoint" "$@"
  filter="$2"
fi

repo='repos/devantler-tech/ksail'
case "$endpoint" in
  "$repo/git/ref/heads/$BRANCH")
    printf 'branch\n' >>calls
    json=$(printf '{"object":{"sha":"%s"}}' "${FIXTURE_CURRENT_HEAD:-$HEAD_SHA}")
    ;;
  "$repo/commits/$HEAD_SHA")
    printf 'commit\n' >>calls
    json=$(printf '{"sha":"%s","commit":{"verification":{"verified":%s}},
      "author":{"login":"%s","id":%s,"type":"Bot"},
      "committer":{"login":"web-flow","id":%s,"type":"User"},
      "parents":[{"sha":"%s"},{"sha":"%s"}]}' \
      "$HEAD_SHA" "${FIXTURE_VERIFIED:-true}" "${FIXTURE_AUTHOR_LOGIN:-botantler-1[bot]}" \
      "${FIXTURE_AUTHOR_ID:-185060876}" "${FIXTURE_COMMITTER_ID:-19864447}" \
      "${FIXTURE_FIRST_PARENT:-$DISPATCH_SHA}" "$FIXTURE_BASE")
    ;;
  "$repo/git/ref/heads/main")
    printf 'main\n' >>calls
    json=$(printf '{"object":{"sha":"%s"}}' "$FIXTURE_MAIN")
    ;;
  "$repo/compare/$FIXTURE_BASE...$FIXTURE_MAIN")
    printf 'compare\n' >>calls
    json=$(printf '{"status":"%s"}' "${FIXTURE_STATUS:-ahead}")
    ;;
  *) unexpected "$endpoint" ;;
esac

if [ -n "$filter" ]; then
  printf '%s\n' "$json" | jq -r "$filter"
else
  printf '%s\n' "$json"
fi
`

// A checkout that names another ref or repository would bring in code the branch admission never
// looked at.
func assertChecksOutOwnCommit(t *testing.T, steps []harnessStep) {
	t.Helper()

	for _, step := range steps {
		if strings.HasPrefix(step.Uses, "actions/checkout@") {
			assert.NotContainsf(t, step.With, "ref",
				"step %q must check out the run's own commit", step.Name)
			assert.NotContainsf(t, step.With, "repository",
				"step %q must stay in this repository", step.Name)
		}
	}
}
