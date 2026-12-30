package ciharness_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

// The one reviewed commit of commit-go-notices.yaml. The caller and the trust policy must both name
// it: with different commits, the called job would get no token.
const commitGoNoticesRevision = "3d7be6110e75f578b04752d1cd37729a7774cfdf"

// The signed main revision that first carried the data-only synchronization job.
const synchronizeGoNoticesRevision = "05ac855d6960b8b7fd68197bd108b246bafa8cae"

const (
	noticeRegenerationWorkflow = ".github/workflows/regenerate-go-notices.yaml"
	synchronizedNoticeHead     = "${{ needs.synchronize.outputs.head }}"
)

// The regeneration workflow runs dependency-graph code for a Dependabot pull request and then
// writes to that pull request's branch (ksail#8334). Those two halves must stay in separate jobs:
// the job that runs the generator holds no write credential, and the job that holds one takes its
// whole authority from the repository trust policy, which must stay exactly the reviewed grant.
func TestRegenerateGoNoticesKeepsGenerationApartFromWriteAuthority(t *testing.T) {
	t.Parallel()

	workflow := readCIWorkflow(t, noticeRegenerationWorkflow)

	regenerate, found := workflow.Jobs["regenerate"]
	require.True(t, found, "regenerate job is missing")
	assert.Equal(
		t,
		map[string]string{"contents": "read", "pull-requests": "read"},
		regenerate.Permissions,
	)
	assert.Equal(
		t,
		"github.ref != format('refs/heads/{0}', github.event.repository.default_branch) && "+
			"startsWith(github.ref, 'refs/heads/dependabot/go_modules/')",
		regenerate.If,
	)
	setup := findHarnessStep(t, regenerate.Steps, "⚙️ Setup Go")
	assert.Equal(t, false, setup.With["cache"])

	for _, step := range regenerate.Steps {
		assert.Falsef(t, strings.HasPrefix(step.Uses, mintAction),
			"step %q must not mint a write token beside the generator", step.Name)
		assert.NotContains(t, step.Uses, "actions/cache")
		assert.NotContains(t, step.Uses, "/restore-go-modules@")
	}
}

func TestRegenerateGoNoticesUsesTheSynchronizedHead(t *testing.T) {
	t.Parallel()

	workflow := readCIWorkflow(t, noticeRegenerationWorkflow)
	synchronize, found := workflow.Jobs["synchronize"]
	require.True(t, found, "synchronize job is missing")
	assert.Equal(t,
		"devantler-tech/ksail/.github/workflows/synchronize-go-notices.yaml@"+
			synchronizeGoNoticesRevision,
		synchronize.Uses,
	)
	assert.Empty(t, synchronize.Steps)
	assert.Equal(t, map[string]string{
		"contents": "read", "pull-requests": "read", "id-token": "write",
	}, synchronize.Permissions)

	regenerate, found := workflow.Jobs["regenerate"]
	require.True(t, found, "regenerate job is missing")
	assert.Equal(t, []string{"synchronize"}, regenerate.Needs)
	admission := findHarnessStep(t, regenerate.Steps, "🔎 Admit the branch")
	assert.Equal(t, synchronizedNoticeHead, admission.Env["HEAD_SHA"])

	checkout := findHarnessStep(t, regenerate.Steps, "📄 Checkout")
	require.True(t, strings.HasPrefix(checkout.Uses, "actions/checkout@"))

	for index, step := range regenerate.Steps {
		if strings.HasPrefix(step.Uses, "actions/checkout@") {
			assert.Equal(t, "${{ github.ref }}", step.With["ref"])
			assert.Equal(t, false, step.With["persist-credentials"])
			assert.NotContains(t, step.With, "repository")
			require.Less(t, index+1, len(regenerate.Steps))
			verification := regenerate.Steps[index+1]
			assert.Equal(t, "Verify the synchronized checkout", verification.Name)
			assert.Equal(t, synchronizedNoticeHead, verification.Env["HEAD_SHA"])
			assert.Contains(t, verification.Run, `"$(git rev-parse HEAD)" != "$HEAD_SHA"`)
			assert.Contains(t, verification.Run, "exit 1")
		}
	}
}

func TestRegenerateGoNoticesCommitsOnlyThroughTheReviewedCommit(t *testing.T) {
	t.Parallel()

	workflow := readCIWorkflow(t, noticeRegenerationWorkflow)

	// The trust policy admits this commit alone, so a branch cannot change the commit job and
	// still get a write token.
	caller, found := workflow.Jobs["commit"]
	require.True(t, found, "commit job is missing")
	assert.ElementsMatch(t, []string{"synchronize", "regenerate"}, caller.Needs)
	assert.Equal(t, "needs.regenerate.outputs.changed == 'true'", caller.If)
	assert.Equal(
		t,
		"devantler-tech/ksail/.github/workflows/commit-go-notices.yaml@"+commitGoNoticesRevision,
		caller.Uses,
	)
	assert.Empty(t, caller.Steps)
	assert.Equal(
		t,
		map[string]string{"contents": "read", "id-token": "write"},
		caller.Permissions,
	)

	var reusable todosWorkflow
	require.NoError(t, yaml.Unmarshal(readRepoFile(t, noticeRegenerationWorkflow), &reusable))
	assert.Equal(t, map[string]any{"head": synchronizedNoticeHead}, reusable.Jobs["commit"].With)
}

// The commit job's whole authority is the repository trust policy, so the policy is compared
// whole: an added grant, App pin or scope, or a wider subject, fails here.
func TestRegenerateGoNoticesTrustPolicyIsExactlyTheReviewedGrant(t *testing.T) {
	t.Parallel()

	policy := readGoNoticeTrustPolicy(t, ".github/chainguard/regenerate-go-notices.sts.yaml")
	assert.Equal(t, map[string]any{
		"issuer": "https://token.actions.githubusercontent.com",
		"subject_pattern": "repo:devantler-tech/ksail:ref:" +
			`refs/heads/dependabot/go_modules/[^:]+`,
		"claim_pattern": map[string]any{
			"repository_owner_id": "178524219",
			"event_name":          "workflow_dispatch",
			"job_workflow_ref": `devantler-tech/ksail/\.github/workflows/` +
				`commit-go-notices\.yaml@` + commitGoNoticesRevision,
		},
		"permissions": map[string]any{"contents": "write"},
	}, policy)
}

func TestSynchronizeGoNoticesTrustPolicyIsExactlyTheReviewedGrant(t *testing.T) {
	t.Parallel()

	const dependabotRef = `refs/heads/dependabot/go_modules/[^:]+`

	policy := readGoNoticeTrustPolicy(t, ".github/chainguard/synchronize-go-notices.sts.yaml")
	assert.Equal(t, map[string]any{
		"issuer":          "https://token.actions.githubusercontent.com",
		"subject_pattern": "repo:devantler-tech/ksail:ref:" + dependabotRef,
		"claim_pattern": map[string]any{
			"repository_owner_id": "178524219",
			"event_name":          "workflow_dispatch",
			"workflow_ref": `devantler-tech/ksail/\.github/workflows/` +
				`regenerate-go-notices\.yaml@` + dependabotRef,
			"job_workflow_ref": `devantler-tech/ksail/\.github/workflows/` +
				`synchronize-go-notices\.yaml@` + synchronizeGoNoticesRevision,
		},
		"permissions": map[string]any{"contents": "write"},
	}, policy)
}

func readGoNoticeTrustPolicy(t *testing.T, path string) map[string]any {
	t.Helper()

	var policy map[string]any

	require.NoError(t, yaml.Unmarshal(readRepoFile(t, path), &policy))

	return policy
}
