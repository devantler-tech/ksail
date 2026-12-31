package ciharness_test

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

// releaseConfigFiles lists the release build configuration that Go tests take as their subject:
// both GoReleaser files, the CD workflow that carries the desktop release job, the setup action
// that job uses, and the scripts the release builds run. pkg/client/kubescape pins a digest of
// every one of them (auditedReleaseConfigDigests), so editing any of them can turn a Go test red.
func releaseConfigFiles() []string {
	return []string{
		".gitattributes",
		".goreleaser.yaml",
		".goreleaser.desktop.yaml",
		".github/workflows/cd.yaml",
		".github/scripts/publish-operator-chart.sh",
		".github/scripts/resolve-release-replay.sh",
		".github/scripts/go-notices.go",
		".github/scripts/download-go-modules.sh",
		".github/scripts/generate-completions.sh",
		".github/scripts/free-disk-space-early.sh",
		".github/actions/release-admission/action.yaml",
		".github/actions/setup-desktop-build/action.yml",
		".github/actions/free-disk-space/free-disk-space.sh",
		"scripts/stage-webui.sh",
	}
}

// releaseConfigTestCommand runs every package whose tests read a release file.
const releaseConfigTestCommand = "go test ./internal/... ./pkg/client/kubescape/... -count=1"

// TestReleaseConfigFilterCoversTheReleaseFiles keeps a pull request that changes only the
// release build configuration from merging with the Go tests about it unexecuted (ksail#7400).
//
// The org-required Go validation gates its test job on Go sources and module files, so on such
// a pull request it skips the suite by its own rule, and the mismatch surfaces later on an
// unrelated Go change. ci.yaml therefore runs those tests itself whenever its release-config
// filter matches; this test pins what that filter matches.
func TestReleaseConfigFilterCoversTheReleaseFiles(t *testing.T) {
	t.Parallel()

	patterns := changesFilterPatterns(t, "release-config")

	for _, path := range releaseConfigFiles() {
		_, err := os.Stat(filepath.Join("..", "..", path))
		require.NoErrorf(t, err, "%s no longer exists: update releaseConfigFiles", path)
		assert.Truef(
			t,
			contractFilterMatches(t, patterns, path),
			"the release-config filter in ci.yaml must match %s, or a pull request editing only "+
				"that file skips the Go tests that assert on it",
			path,
		)
	}

	// The gate lives in ci.yaml, so a pull request that edits only ci.yaml must still run it.
	assert.True(
		t,
		contractFilterMatches(t, patterns, ".github/workflows/ci.yaml"),
		"the release-config filter must include ci.yaml, which defines the gated job",
	)

	// The matcher must be able to say no, or the assertions above could never fail.
	assert.False(
		t,
		contractFilterMatches(t, patterns, "README.md"),
		"negative control: the release-config filter must not match unrelated files",
	)
}

// TestReleaseConfigChangesRunTheGoTests pins the job the release-config filter feeds: it runs
// the tests that read release files on a matching pull request, and the required-checks aggregator counts its
// result, so a red run blocks the merge instead of being recorded as an ordinary skip.
func TestReleaseConfigChangesRunTheGoTests(t *testing.T) {
	t.Parallel()

	workflow := readCIWorkflow(t, ".github/workflows/ci.yaml")

	assert.Contains(
		t,
		changesJobOutputs(t)["release-config"],
		"steps.filter.outputs.release-config",
		"the changes job must publish the release-config filter result",
	)

	job, found := workflow.Jobs["test-release-config"]
	require.True(t, found, "test-release-config job is missing")
	assert.Contains(t, job.Needs, "changes")
	assert.Contains(t, job.If, pullRequestOrMergeQueueCondition)
	assert.Contains(t, job.If, "needs.changes.outputs.release-config == 'true'")

	// -count=1 is load-bearing: the suite's subject here is files the Go build graph cannot see,
	// so a cached PASS from an earlier run would be replayed over the changed configuration.
	testStep := findHarnessStep(t, job.Steps, "🧪 Test")
	assert.Equal(t, releaseConfigTestCommand, strings.TrimSpace(testStep.Run))

	aggregator, found := workflow.Jobs["require-checks-in-pr"]
	require.True(t, found, "require-checks-in-pr job is missing")
	assert.True(
		t,
		slices.Contains(aggregator.Needs, "test-release-config"),
		"the required-checks aggregator must wait for test-release-config",
	)

	var aggregateStep harnessStep

	for _, step := range aggregator.Steps {
		if strings.HasPrefix(step.Uses, "devantler-tech/.github/actions/aggregate-job-checks@") {
			aggregateStep = step
		}
	}

	assert.Contains(
		t,
		stringValue(aggregateStep.With["job-results"]),
		"needs.test-release-config.result",
		"the required-checks aggregator must count test-release-config's result",
	)
}

// TestReleaseConfigTestsCoverEveryReader fails when Go code outside the packages that
// test-release-config runs names a release file: a pull request changing only that file could
// otherwise merge without running a test that reads it. Helpers count, because a test may read
// the file through them.
func TestReleaseConfigTestsCoverEveryReader(t *testing.T) {
	t.Parallel()

	root := filepath.Join("..", "..")
	references := releaseFileReferences()
	readers := 0

	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}

		if entry.IsDir() {
			if slices.Contains(
				[]string{".git", ".claude", "node_modules", "vendor"},
				entry.Name(),
			) {
				return filepath.SkipDir
			}

			return nil
		}

		if !strings.HasSuffix(path, ".go") {
			return nil
		}

		relative, err := filepath.Rel(root, path)
		if err != nil {
			return fmt.Errorf("resolve %s: %w", path, err)
		}

		relative = filepath.ToSlash(relative)

		file := namedReleaseFile(t, path, references)
		if file == "" {
			return nil
		}

		readers++

		assert.Truef(
			t,
			strings.HasPrefix(relative, "internal/") ||
				strings.HasPrefix(relative, "pkg/client/kubescape/"),
			"%s names %s, but test-release-config in ci.yaml does not run its package: "+
				"add the package to that job and to this test",
			relative, file,
		)

		return nil
	})
	require.NoError(t, err)
	assert.Positive(t, readers, "no Go file names a release file, so this check examined nothing")
}

type releaseFileReference struct {
	file string
	name string
}

// Resolve the names once for the repository walk, in releaseConfigFiles order.
func releaseFileReferences() []releaseFileReference {
	var references []releaseFileReference

	for _, file := range releaseConfigFiles() {
		names := []string{filepath.Base(file)}

		switch {
		case strings.HasPrefix(names[0], "action.y"):
			names = []string{filepath.Base(filepath.Dir(file))}
		case names[0] == "cd.yaml":
			// Whole path or last path element, so "abcd.yaml" does not count.
			names = []string{"workflows/cd.yaml", "\"cd.yaml\""}
		}

		for _, name := range names {
			references = append(references, releaseFileReference{file: file, name: name})
		}
	}

	return references
}

// namedReleaseFile returns the first release file that a non-comment line of a Go file names.
func namedReleaseFile(t *testing.T, path string, references []releaseFileReference) string {
	t.Helper()

	content, err := os.ReadFile(path) //nolint:gosec // The path comes from walking this repository.
	require.NoError(t, err)

	// Most files name no release file, so only check comments and line order on a hit.
	source := string(content)

	if !slices.ContainsFunc(references, func(ref releaseFileReference) bool {
		return strings.Contains(source, ref.name)
	}) {
		return ""
	}

	for line := range strings.Lines(source) {
		if strings.HasPrefix(strings.TrimSpace(line), "//") {
			continue
		}

		for _, ref := range references {
			if strings.Contains(line, ref.name) {
				return ref.file
			}
		}
	}

	return ""
}

// changesJobOutputs returns the outputs ci.yaml's changes job publishes.
func changesJobOutputs(t *testing.T) map[string]string {
	t.Helper()

	var workflow struct {
		Jobs map[string]struct {
			Outputs map[string]string `yaml:"outputs"`
		} `yaml:"jobs"`
	}

	require.NoError(t, yaml.Unmarshal(readRepoFile(t, ".github/workflows/ci.yaml"), &workflow))

	changesJob, found := workflow.Jobs["changes"]
	require.True(t, found, "changes job is missing")

	return changesJob.Outputs
}
