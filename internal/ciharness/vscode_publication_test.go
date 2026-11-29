package ciharness_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

const (
	vscodePublicationJob = "vscode-marketplace"
	vscodeTrustedStep    = "📤 Publish to VS Code Marketplace"
)

// TestVSCodePublicationUsesWorkflowIdentity keeps the Marketplace publication on the workflow's own
// identity, with no stored token beside it.
func TestVSCodePublicationUsesWorkflowIdentity(t *testing.T) {
	t.Parallel()

	const build = "needs.validate-release-ref.outputs.release-mode == 'build'"

	job := readReleaseJobs(t)[vscodePublicationJob]

	trusted := findHarnessStep(t, job.Steps, vscodeTrustedStep)
	assert.Equal(t, build, trusted.If)
	assert.Empty(t, trusted.Env, "the publication needs no stored token")
	assert.False(t, trusted.ContinueOnError, "a failed publication must not pass")
	assert.Equal(
		t,
		`npx --no-install vsce publish --oidc --packagePath ksail_"${GITHUB_REF_NAME#v}".vsix`,
		trusted.Run,
	)

	download := findHarnessStep(t, job.Steps, "📥 Download the released VSIX")
	assert.True(t, strings.HasPrefix(download.Uses, "actions/download-artifact@"))
	assert.Equal(t, "release-vscode", download.With["name"])
}

// TestVSCodePublicationIsIsolated keeps the Marketplace identity away from every job that builds the
// extension, the stored token out of every job, and the release independent of the Marketplace.
func TestVSCodePublicationIsIsolated(t *testing.T) {
	t.Parallel()

	jobs := readReleaseJobs(t)
	job := jobs[vscodePublicationJob]

	assert.Equal(t, []string{"validate-release-ref", "vscode-extension"}, job.Needs)
	assert.Equal(t, map[string]string{"contents": "read", "id-token": "write"}, job.Permissions)
	assert.Equal(t, map[string]string{"contents": "read"}, jobs["vscode-extension"].Permissions)
	assert.Empty(t, job.If)
	assert.False(t, job.ContinueOnError, "a failed publication must turn the run red")

	install := findHarnessStep(
		t,
		job.Steps,
		"📦 Install the publisher without running install scripts",
	)
	assert.Equal(t, "npm ci --ignore-scripts", install.Run)

	for name, other := range jobs {
		assert.NotContainsf(
			t, other.Needs, vscodePublicationJob,
			"%s must not wait for, or fail with, the Marketplace", name,
		)

		for _, step := range other.Steps {
			for _, value := range step.Env {
				assert.NotContainsf(
					t, value, "secrets.VSCE_PAT",
					"%s must not read a Marketplace token", name,
				)
			}
		}
	}
}
