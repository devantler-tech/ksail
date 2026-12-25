package ciharness_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

const mintAction = "octo-sts/action@"

// The commit workflow holds the only write token of the notice regeneration (ksail#8334), so it
// must take that token from the broker and treat what its caller hands over as data.
func TestCommitGoNoticesTreatsGeneratedFilesAsData(t *testing.T) {
	t.Parallel()

	commit, found := readCIWorkflow(t, ".github/workflows/commit-go-notices.yaml").Jobs["commit"]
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

	assertChecksOutOwnCommit(t, commit.Steps)

	// The commit job treats the generated files as data: it must never run the generator, a
	// build or a repository script while the write token exists.
	for _, step := range commit.Steps {
		for _, command := range []string{"make ", "go test", "go run", "go build", "bash ."} {
			assert.NotContainsf(t, step.Run, command,
				"commit step %q must not execute %q", step.Name, command)
		}
	}
}

// What may be committed, and where, must come from this file and from GitHub, never from the
// caller: a changed caller on a branch may only choose the patch.
func TestCommitGoNoticesTakesNothingButThePatchFromItsCaller(t *testing.T) {
	t.Parallel()

	contents := readRepoFile(t, ".github/workflows/commit-go-notices.yaml")

	var workflow struct {
		On   map[string]any `yaml:"on"`
		Jobs map[string]any `yaml:"jobs"`
	}

	require.NoError(t, yaml.Unmarshal(contents, &workflow))
	assert.Equal(t, map[string]any{"workflow_call": nil}, workflow.On)
	assert.Len(t, workflow.Jobs, 1)

	commit := findHarnessStep(
		t,
		readCIWorkflow(t, ".github/workflows/commit-go-notices.yaml").Jobs["commit"].Steps,
		"📤 Commit the regenerated notices",
	)
	assert.Equal(t, "${{ github.ref_name }}", commit.Env["BRANCH"])
	assert.Equal(t, "${{ github.sha }}", commit.Env["HEAD_SHA"])
	assert.Equal(t, "${{ github.repository }}", commit.Env["REPO"])
	assert.Contains(t, commit.Run, "allowed='^(\\.github/go-notice-receipts\\.json|"+
		"notices/go/[a-z0-9-]+/(THIRD_PARTY_NOTICES\\.txt|manifest\\.json))$'\n")
	assert.Equal(t, 1, strings.Count(commit.Run, "allowed="))
}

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
