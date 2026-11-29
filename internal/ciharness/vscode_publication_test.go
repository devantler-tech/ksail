package ciharness_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestVSCodePublicationUsesWorkflowIdentity keeps the Marketplace publication on the workflow's own
// identity, with the stored token only as its fallback, and keeps that identity away from every job
// that builds the extension.
func TestVSCodePublicationUsesWorkflowIdentity(t *testing.T) {
	t.Parallel()

	const build = "needs.validate-release-ref.outputs.release-mode == 'build'"

	jobs := readReleaseJobs(t)
	job := jobs["vscode-marketplace"]

	assert.Equal(t, []string{"validate-release-ref", "vscode-extension"}, []string(job.Needs))
	assert.Equal(t, map[string]string{"contents": "read", "id-token": "write"}, job.Permissions)
	assert.Empty(t, job.If)
	assert.False(t, job.ContinueOnError, "a failed publication must turn the run red")

	for name, other := range jobs {
		assert.NotContainsf(
			t, other.Needs, "vscode-marketplace",
			"%s must not wait for, or fail with, the Marketplace", name,
		)
	}

	assert.Equal(t, map[string]string{"contents": "read"}, jobs["vscode-extension"].Permissions)

	trusted := findHarnessStep(t, job.Steps, "📤 Publish to VS Code Marketplace")
	assert.Equal(t, "trusted", trusted.ID)
	assert.Equal(t, build, trusted.If)
	assert.Empty(t, trusted.Env, "the trusted publication must not see the stored token")
	assert.True(t, trusted.ContinueOnError, "the stored token still backs it up")
	assert.Equal(
		t, `npx --no-install vsce publish --oidc --packagePath ksail_"${GITHUB_REF_NAME#v}".vsix`, trusted.Run,
	)

	fallback := findHarnessStep(t, job.Steps, "🛟 Publish with the stored token")
	assert.Equal(t, build+" && steps.trusted.outcome == 'failure'", fallback.If)
	assert.False(t, fallback.ContinueOnError, "a publication that fails both ways must not pass")
	assert.Contains(t, fallback.Run, "--skip-duplicate")
	assert.Less(
		t,
		harnessStepIndex(t, job.Steps, trusted.Name),
		harnessStepIndex(t, job.Steps, fallback.Name),
	)

	install := findHarnessStep(t, job.Steps, "📦 Install the publisher without running install scripts")
	assert.Equal(t, "npm ci --ignore-scripts", install.Run)

	download := findHarnessStep(t, job.Steps, "📥 Download the released VSIX")
	assert.True(t, strings.HasPrefix(download.Uses, "actions/download-artifact@"))
	assert.Equal(t, "release-vscode", download.With["name"])

	readers := 0

	for name, other := range jobs {
		for _, step := range other.Steps {
			for _, value := range step.Env {
				if strings.Contains(value, "secrets.VSCE_PAT") {
					readers++

					require.Equal(t, "vscode-marketplace", name)
					require.Equal(t, fallback.Name, step.Name)
				}
			}
		}
	}

	assert.Equal(t, 1, readers)
}
