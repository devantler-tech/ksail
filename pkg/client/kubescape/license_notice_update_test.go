package kubescape_test

import "testing"

// Update mode in a hosted run rewrites the recipient notices instead of comparing
// them. Only the dispatched regeneration workflow on main may do that; every
// validation event must keep failing on stale notices (ksail#8334).
func TestHostedNoticeRegenerationAdmitsOnlyTheDispatchedWorkflow(t *testing.T) {
	t.Parallel()

	const (
		workflows = "devantler-tech/ksail/.github/workflows/"
		admitted  = workflows + "regenerate-go-notices.yaml@refs/heads/main"
	)

	for name, testCase := range map[string]struct {
		event, workflowRef string
		want               bool
	}{
		"dispatched regeneration on main": {"workflow_dispatch", admitted, true},
		"pull request validation": {
			"pull_request", workflows + "ci.yaml@refs/pull/1/merge", false,
		},
		"merge queue validation": {
			"merge_group", workflows + "ci.yaml@refs/heads/gh-readonly-queue/main/pr-1", false,
		},
		"push validation on main": {"push", workflows + "ci.yaml@refs/heads/main", false},
		"dispatched CI on main": {
			"workflow_dispatch", workflows + "ci.yaml@refs/heads/main", false,
		},
		"regeneration by another event": {"pull_request", admitted, false},
		"regeneration from a branch": {
			"workflow_dispatch", workflows + "regenerate-go-notices.yaml@refs/heads/feature", false,
		},
		"regeneration in a fork": {
			"workflow_dispatch",
			"someone/ksail/.github/workflows/regenerate-go-notices.yaml@refs/heads/main",
			false,
		},
		"local run": {"", "", false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			got := hostedNoticeRegenerationAdmitted(testCase.event, testCase.workflowRef)
			if got != testCase.want {
				t.Fatalf("admitted = %t, want %t", got, testCase.want)
			}
		})
	}
}
