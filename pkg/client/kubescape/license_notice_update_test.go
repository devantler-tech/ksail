package kubescape_test

import (
	"path/filepath"
	"testing"
)

// Update mode in a hosted run rewrites the recipient notices instead of comparing
// them. Only the dispatched regeneration workflow on a Dependabot Go module branch
// may do that; every validation event must keep failing on stale notices
// (ksail#8334).
func TestHostedNoticeRegenerationAdmitsOnlyTheDispatchedWorkflow(t *testing.T) {
	t.Parallel()

	const (
		workflows  = "devantler-tech/ksail/.github/workflows/"
		regenerate = workflows + "regenerate-go-notices.yaml@refs/heads/"
		admitted   = regenerate + "dependabot/go_modules/github.com/example/module-1.2.3"
	)

	for name, testCase := range map[string]struct {
		event, workflowRef string
		want               bool
	}{
		"dispatched regeneration on a Go module bump": {"workflow_dispatch", admitted, true},
		"pull request validation": {
			"pull_request", workflows + "ci.yaml@refs/pull/1/merge", false,
		},
		"merge queue validation": {
			"merge_group", workflows + "ci.yaml@refs/heads/gh-readonly-queue/main/pr-1", false,
		},
		"push validation on main": {"push", workflows + "ci.yaml@refs/heads/main", false},
		"dispatched CI on a Go module bump": {
			"workflow_dispatch",
			workflows + "ci.yaml@refs/heads/dependabot/go_modules/github.com/example/module-1.2.3",
			false,
		},
		"regeneration by another event": {"pull_request", admitted, false},
		"regeneration on main":          {"workflow_dispatch", regenerate + "main", false},
		"regeneration on another branch": {
			"workflow_dispatch", regenerate + "feature/dependabot/go_modules/x", false,
		},
		"regeneration on another ecosystem's bump": {
			"workflow_dispatch", regenerate + "dependabot/npm_and_yarn/docs/astro-6.0.0", false,
		},
		"regeneration in a fork": {
			"workflow_dispatch",
			"someone/ksail/.github/workflows/regenerate-go-notices.yaml" +
				"@refs/heads/dependabot/go_modules/github.com/example/module-1.2.3",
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

func TestNoticeCandidateRequiresHostedCompareOptIn(t *testing.T) {
	temporary := t.TempDir()
	validReportPath := filepath.Join(temporary, licenseReportFolder)
	t.Setenv("RUNNER_TEMP", temporary)

	for _, testCase := range []struct {
		name, requested, reportPath, actions, runner string
		update, want                                 bool
	}{
		{"hosted compare", "1", validReportPath, "true", "github-hosted", false, true},
		{"update", "1", validReportPath, "true", "github-hosted", true, false},
		{"no opt-in", "", validReportPath, "true", "github-hosted", false, false},
		{"no report path", "1", "", "true", "github-hosted", false, false},
		{"different report path", "1", temporary, "true", "github-hosted", false, false},
		{"self-hosted", "1", validReportPath, "true", "self-hosted", false, false},
		{"local", "1", validReportPath, "", "github-hosted", false, false},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Setenv("KSAIL_PRESERVE_NOTICE_CANDIDATE", testCase.requested)
			t.Setenv("KSAIL_GO_LICENSE_REPORT_DIR", testCase.reportPath)
			t.Setenv("GITHUB_ACTIONS", testCase.actions)
			t.Setenv("RUNNER_ENVIRONMENT", testCase.runner)

			if got := noticeCandidateRequested(testCase.update); got != testCase.want {
				t.Fatalf("candidate requested = %t, want %t", got, testCase.want)
			}
		})
	}
}
