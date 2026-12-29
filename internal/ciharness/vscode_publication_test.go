package ciharness_test

import (
	"archive/zip"
	"encoding/json"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	vscodePublicationJob = "vscode-marketplace"
	vscodeTrustedStep    = "📤 Publish to VS Code Marketplace"
	vscodeVSIXComparator = "compare-marketplace-vsix.go"
)

// TestVSCodePublicationUsesWorkflowIdentity keeps the Marketplace publication on the workflow's own
// identity, with no stored token beside it.
func TestVSCodePublicationUsesWorkflowIdentity(t *testing.T) {
	t.Parallel()

	const build = "needs.validate-release-ref.outputs.release-mode == 'build'"

	job := readReleaseJobs(t)[vscodePublicationJob]

	check := findHarnessStep(t, job.Steps, "🔎 Verify an existing Marketplace package")
	assert.Equal(t, build+" && github.run_attempt > 1", check.If)
	assert.False(
		t,
		check.ContinueOnError,
		"an unverifiable Marketplace package must stop publication",
	)

	trusted := findHarnessStep(t, job.Steps, vscodeTrustedStep)
	assert.Equal(t, build+" && steps.marketplace.outputs.reuse != 'true'", trusted.If)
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

// TestVSCodePublicationLooksUpItsOwnPackage ties the package a retried release looks up to the
// extension it publishes, so a rename cannot leave one of them behind.
func TestVSCodePublicationLooksUpItsOwnPackage(t *testing.T) {
	t.Parallel()

	var extension struct {
		Name      string `json:"name"`
		Publisher string `json:"publisher"`
	}

	require.NoError(t, json.Unmarshal(readRepoFile(t, "vsce/package.json"), &extension))
	// The Marketplace never frees a name: `ksail` belongs to the listing under this publisher ID.
	assert.Equal(t, "devantler", extension.Publisher)
	assert.Equal(t, "ksail", extension.Name)

	job := readReleaseJobs(t)[vscodePublicationJob]
	check := findHarnessStep(t, job.Steps, "🔎 Verify an existing Marketplace package")
	assert.Contains(t, check.Run, "publisher="+extension.Publisher+"\n")
	assert.Contains(t, check.Run, "extension="+extension.Name+"\n")
}

func TestVSCodePublicationComparesPackageContents(t *testing.T) {
	t.Parallel()

	const (
		manifest    = "extension.vsixmanifest"
		packageJSON = "extension/package.json"
	)

	want := []marketplaceFixtureEntry{{manifest, "manifest"}, {packageJSON, "package"}}

	program := readRepoFile(t, ".github/scripts/"+vscodeVSIXComparator)
	for _, test := range []struct {
		name    string
		entries []marketplaceFixtureEntry
		match   bool
	}{
		{"different ZIP metadata", []marketplaceFixtureEntry{{packageJSON, "package"}, {manifest, "manifest"}}, true},
		{"changed payload", []marketplaceFixtureEntry{{manifest, "manifest"}, {packageJSON, "changed"}}, false},
		{
			"extra member",
			[]marketplaceFixtureEntry{{manifest, "manifest"}, {packageJSON, "package"}, {"extra", "file"}},
			false,
		},
		{
			"duplicate member",
			[]marketplaceFixtureEntry{{manifest, "manifest"}, {packageJSON, "package"}, {packageJSON, "package"}},
			false,
		},
		{
			"unsafe member",
			[]marketplaceFixtureEntry{{manifest, "manifest"}, {packageJSON, "package"}, {"../package.json", "file"}},
			false,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			directory := prepareMarketplaceComparisonFixture(t, program, want, test.entries)
			command := exec.CommandContext(
				t.Context(),
				"go",
				"run",
				vscodeVSIXComparator,
				"expected.vsix",
				"candidate.vsix",
			)
			command.Dir = directory

			output, err := command.CombinedOutput()
			if test.match {
				require.NoErrorf(t, err, "%s", output)
			} else {
				require.Error(t, err)
				require.Contains(t, string(output), "Marketplace VSIX verification failed")
			}
		})
	}
}

func prepareMarketplaceComparisonFixture(
	t *testing.T, program []byte, expected, candidate []marketplaceFixtureEntry,
) string {
	t.Helper()

	directory := t.TempDir()
	root, err := os.OpenRoot(directory)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, root.Close()) })

	require.NoError(t, root.WriteFile(vscodeVSIXComparator, program, 0o600))
	writeMarketplaceFixture(t, root, "expected.vsix", expected, 1)
	writeMarketplaceFixture(t, root, "candidate.vsix", candidate, 2)

	return directory
}

type marketplaceFixtureEntry struct{ name, content string }

func writeMarketplaceFixture(
	t *testing.T, root *os.Root, filename string, entries []marketplaceFixtureEntry, day int,
) {
	t.Helper()

	file, err := root.Create(filename)

	require.NoError(t, err)
	defer func() { require.NoError(t, file.Close()) }()

	writer := zip.NewWriter(file)

	for _, entry := range entries {
		header := &zip.FileHeader{
			Name:     entry.name,
			Method:   zip.Deflate,
			Modified: time.Date(2026, 12, day, 0, 0, 0, 0, time.UTC),
		}
		header.SetMode(0o644)
		member, createErr := writer.CreateHeader(header)
		require.NoError(t, createErr)

		_, err = member.Write([]byte(entry.content))
		require.NoError(t, err)
	}

	require.NoError(t, writer.Close())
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

// TestOpenVSXPublicationSendsTheReleasedPackage keeps every step that reaches Open VSX skipped until
// it is switched on, on the workflow's own identity, and on the file that the release carries.
func TestOpenVSXPublicationSendsTheReleasedPackage(t *testing.T) {
	t.Parallel()

	const name = "open-vsx"

	jobs := readReleaseJobs(t)
	job := jobs[name]

	assert.Equal(t, []string{"validate-release-ref", "vscode-extension"}, job.Needs)
	assert.Equal(t, map[string]string{"contents": "read", "id-token": "write"}, job.Permissions)
	assert.False(t, job.ContinueOnError, "a failed publication must turn the run red")

	install := findHarnessStep(
		t, job.Steps, "📦 Install the publisher without running install scripts",
	)
	assert.Equal(t, "npm ci --ignore-scripts", install.Run)

	download := findHarnessStep(t, job.Steps, "📥 Download the released VSIX")
	assert.Equal(t, "release-vscode", download.With["name"])

	repeated := findHarnessStep(t, job.Steps, "📥 Download the VSIX from the published release")
	assert.Equal(
		t,
		`gh release download "$GITHUB_REF_NAME" --repo "$GITHUB_REPOSITORY" `+
			`--pattern ksail_"${GITHUB_REF_NAME#v}".vsix`,
		repeated.Run,
	)

	publish := findHarnessStep(t, job.Steps, "📤 Publish to Open VSX")
	assert.Empty(t, publish.Env, "the publication needs no stored token")
	assert.Equal(
		t,
		"npx --no-install ovsx publish --trusted-publishing --skip-duplicate "+
			`ksail_"${GITHUB_REF_NAME#v}".vsix`,
		publish.Run,
	)

	const (
		switchedOn = "vars.OPEN_VSX_PUBLISHING == 'true'"
		modeIs     = switchedOn + " && needs.validate-release-ref.outputs.release-mode == "
	)

	assert.Equal(t, switchedOn, install.If)
	assert.Equal(t, modeIs+"'build'", download.If)
	assert.Equal(t, modeIs+"'verify'", repeated.If)
	assert.Equal(
		t,
		switchedOn,
		publish.If,
		"a repeated run must publish what an earlier one could not",
	)

	for other := range jobs {
		assert.NotContainsf(t, jobs[other].Needs, name, "%s must not wait for Open VSX", other)
	}
}
