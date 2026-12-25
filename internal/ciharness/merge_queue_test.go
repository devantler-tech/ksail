package ciharness_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const pullRequestOrMergeQueueCondition = `contains(fromJSON('["pull_request","merge_group"]'), github.event_name)`

// The merge queue builds a change on top of the ones ahead of it, so its run is the only one that
// tests exactly what lands on main. A skipped job counts as passed there, and a condition that
// leaves the queue out would merge untested code. Every required job must therefore run in the queue
// or be named here with its reason.
func TestMergeQueueRunsTheChecksOfAPullRequest(t *testing.T) {
	t.Parallel()

	leftOut := map[string]string{
		"ci-go":                  "home-isolation tests the whole module in the queue",
		"wait-for-validate-go":   "nothing in the queue waits for the shared Go workflow",
		"publish-go-build-cache": "only main publishes the shared build cache",
		"generate":               "repairs files on a branch",
		"auto-commit":            "repairs files on a branch",
		"audit-docs":             "repairs files on a branch",
		"audit-vsce":             "repairs files on a branch",
		"local-recovery-trial":   "runs only when someone starts it",
	}

	workflow := readCIWorkflow(t, ".github/workflows/ci.yaml")
	required := workflow.Jobs["require-checks-in-pr"].Needs
	require.NotEmpty(t, required)

	for _, name := range required {
		job, found := workflow.Jobs[name]
		require.True(t, found, name)

		if _, skipped := leftOut[name]; skipped {
			assert.False(t, runsInMergeQueue(job.If), name)
			delete(leftOut, name)

			continue
		}

		assert.True(t, runsInMergeQueue(job.If), "%s does not run in the merge queue", name)
	}

	assert.Empty(t, leftOut, "these jobs are no longer required checks")
}

// runsInMergeQueue reports whether a job condition admits a merge queue run: it either ignores the
// event or names the queue as one of the events it accepts.
func runsInMergeQueue(condition string) bool {
	return !strings.Contains(condition, "github.event_name") ||
		strings.Contains(condition, pullRequestOrMergeQueueCondition) ||
		strings.Contains(condition, "github.event_name == 'merge_group'")
}

// Only the run that built it could read a pull request's or a queue entry's copy of the binary, so
// the shared cache space stays free for main and for runs that someone starts.
func TestBuildArtifactSavesTheBinaryOnlyForStartedRuns(t *testing.T) {
	t.Parallel()

	job := readCIWorkflow(t, ".github/workflows/ci.yaml").Jobs["build-artifact"]
	step := findHarnessStep(t, job.Steps, "📦 Cache KSail Binary")

	assert.Equal(
		t,
		"${{ github.event_name == 'workflow_dispatch' }}",
		stringValue(step.With["save"]),
	)
}

// The test hosts look up the node images by these outputs. An empty one makes them pull every image
// from the registries, which is slower but passes, so nothing else would report it.
func TestMirrorJobPublishesTheNodeImageArtifacts(t *testing.T) {
	t.Parallel()

	job := readCIWorkflow(t, ".github/workflows/ci.yaml").Jobs["warm-mirror-cache"]

	for _, name := range []string{"kwok-images", "distribution-images"} {
		assert.Equal(
			t,
			"${{ steps."+name+".outputs.artifact-id }}",
			job.Outputs[name+"-artifact-id"],
		)

		index := slices.IndexFunc(job.Steps, func(step harnessStep) bool { return step.ID == name })
		require.NotEqual(t, -1, index, name)
		assert.Contains(t, job.Steps[index].Uses, "actions/upload-artifact@", name)
		assert.Equal(t, "steps.warm.outputs."+name+"-saved == 'true'", job.Steps[index].If, name)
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
