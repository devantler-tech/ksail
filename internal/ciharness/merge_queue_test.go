package ciharness_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const pullRequestOrMergeQueueCondition = `contains(fromJSON('["pull_request","merge_group"]'), github.event_name)`

// The merge queue builds a change on top of the ones ahead of it, so its run is the only one that
// tests exactly what lands on main. A skipped job counts as passed there, and a condition that
// leaves the queue out would merge untested code.
func TestMergeQueueRunsTheChecksOfAPullRequest(t *testing.T) {
	t.Parallel()

	workflow := readCIWorkflow(t, ".github/workflows/ci.yaml")

	for _, name := range []string{
		"changes",
		"home-isolation",
		"vscode-extension",
		"copilot-plugin",
		"operator-chart-lint",
		"verify-dependency-test-graph",
		"verify-todos-workflow-contract",
	} {
		job, found := workflow.Jobs[name]
		require.True(t, found, name)
		assert.NotContains(t, job.If, "github.event_name", name)
	}

	for _, name := range []string{
		"build-artifact",
		"build-calico-baseline",
		"build-docs",
		"operator-chart-e2e",
		"test-release-config",
	} {
		job, found := workflow.Jobs[name]
		require.True(t, found, name)
		assert.Contains(t, job.If, pullRequestOrMergeQueueCondition, name)
	}

	for _, name := range []string{"warm-mirror-cache", "system-test-docker"} {
		job, found := workflow.Jobs[name]
		require.True(t, found, name)
		assert.Contains(
			t,
			job.If,
			"(github.event_name == 'merge_group' && needs.changes.outputs.system-test == 'true')",
			name,
		)
	}
}

// Nothing can be committed to a merge queue branch, so the jobs that repair files stay out of it.
func TestMergeQueueNeverWrites(t *testing.T) {
	t.Parallel()

	workflow := readCIWorkflow(t, ".github/workflows/ci.yaml")

	for _, name := range []string{"generate", "audit-docs", "audit-vsce", "auto-commit"} {
		job, found := workflow.Jobs[name]
		require.True(t, found, name)
		assert.Contains(t, job.If, "github.event_name != 'merge_group'", name)
	}
}
