package ciharness_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

// The regeneration workflow runs dependency-graph code for a Dependabot pull request and then
// writes to that pull request's branch (ksail#8334). Those two halves must stay in separate jobs:
// the job that runs the generator holds no write credential, and the job that holds one takes its
// whole authority from the repository trust policy, which must stay exactly the reviewed grant.
func TestRegenerateGoNoticesKeepsGenerationApartFromWriteAuthority(t *testing.T) {
	t.Parallel()

	const mintAction = "octo-sts/action@"

	workflow := readCIWorkflow(t, ".github/workflows/regenerate-go-notices.yaml")

	regenerate, found := workflow.Jobs["regenerate"]
	require.True(t, found, "regenerate job is missing")
	assert.Equal(
		t,
		map[string]string{"contents": "read", "pull-requests": "read"},
		regenerate.Permissions,
	)

	for _, step := range regenerate.Steps {
		assert.Falsef(t, strings.HasPrefix(step.Uses, mintAction),
			"step %q must not mint a write token beside the generator", step.Name)
	}

	commit, found := workflow.Jobs["commit"]
	require.True(t, found, "commit job is missing")
	assert.Equal(t, []string{"regenerate"}, commit.Needs)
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

	// Both jobs run on the dispatched Dependabot branch itself. A checkout that names another ref
	// would bring in code the branch admission never looked at.
	for _, step := range append(slices.Clone(regenerate.Steps), commit.Steps...) {
		if strings.HasPrefix(step.Uses, "actions/checkout@") {
			assert.NotContainsf(t, step.With, "ref",
				"step %q must check out the run's own commit", step.Name)
			assert.NotContainsf(t, step.With, "repository",
				"step %q must stay in this repository", step.Name)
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

// The commit job's whole authority is the repository trust policy, so the policy is compared
// whole: an added grant, App pin or scope, or a wider subject, fails here.
func TestRegenerateGoNoticesTrustPolicyIsExactlyTheReviewedGrant(t *testing.T) {
	t.Parallel()

	var policy map[string]any

	require.NoError(t, yaml.Unmarshal(
		readRepoFile(t, ".github/chainguard/regenerate-go-notices.sts.yaml"), &policy,
	))
	assert.Equal(t, map[string]any{
		"issuer": "https://token.actions.githubusercontent.com",
		"subject_pattern": "repo:devantler-tech/ksail:ref:" +
			`refs/heads/dependabot/go_modules/[^:]+`,
		"claim_pattern": map[string]any{
			"repository_owner_id": "178524219",
			"event_name":          "workflow_dispatch",
			"job_workflow_ref": `devantler-tech/ksail/\.github/workflows/` +
				`regenerate-go-notices\.yaml@refs/heads/dependabot/go_modules/[^:]+`,
		},
		"permissions": map[string]any{"contents": "write"},
	}, policy)
}
