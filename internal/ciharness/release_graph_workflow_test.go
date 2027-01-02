package ciharness_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

// otherReleaseAuditInputs lists files the release audit reads besides those it keeps a digest of.
func otherReleaseAuditInputs() []string {
	return []string{
		".github/workflows/ci.yaml",
		"go.mod",
		"go.sum",
		".github/go-license-policy.json",
		"LICENSE",
		"internal/licensepolicy/policy.go",
		"internal/moduleintegrity/verify.go",
		"internal/gonotices/bundle.go",
		".github/go-notice-materials.json",
		".github/go-notice-receipts.json",
		"notices/go/cli-linux-amd64/manifest.json",
		"notices/go/desktop-windows-amd64/THIRD_PARTY_NOTICES.txt",
		".github/scripts/go-notices.go",
		".github/scripts/go-notices-release.test.sh",
		"third_party/otelzap/KSail-PATCH.md",
		"third_party/go-archive/KSail-PATCH.md",
		"third_party/cel-go/LICENSE",
		".govulncheck-allow.txt",
		"pkg/client/kubescape/cilium_linkage_test.go",
		"desktop/main.go",
		"web/ui/package.json",
		"web/ui/package-lock.json",
		"web/ui/tests/cluster-identity.spec.ts",
		"internal/ciharness/release_graph_workflow_test.go",
	}
}

// A release-only edit must run the dependency audit before merge, even though the shared Go
// validator skips tests when no Go source or module file changed.
func TestReleaseGraphAuditRunsForReleaseOnlyChanges(t *testing.T) {
	t.Parallel()

	workflow := readCIWorkflow(t, ".github/workflows/ci.yaml")
	job, found := workflow.Jobs["release-graph-audit"]
	require.True(t, found, "release-only changes need a dependency-audit job")
	assert.Contains(t, job.Needs, "changes")
	assert.Equal(t, "needs.changes.outputs.release-graph-audit == 'true'", job.If)
	assert.False(t, job.ContinueOnError)
	assert.Equal(t, "${{ steps.filter.outputs.release-graph-audit }}",
		workflow.Jobs["changes"].Outputs["release-graph-audit"])

	filter := findHarnessStep(t, workflow.Jobs["changes"].Steps, "🔍 Filter paths")

	var filters map[string][]string
	require.NoError(t, yaml.Unmarshal([]byte(stringValue(filter.With["filters"])), &filters))
	patterns := filters["release-graph-audit"]
	require.NotEmpty(t, patterns)

	inputs := append(auditedReleaseInputPaths(t), otherReleaseAuditInputs()...)
	for _, input := range inputs {
		assert.Truef(t, contractFilterMatches(t, patterns, input),
			"changing only %s must run the shipped dependency audit", input)
	}

	assert.False(t, contractFilterMatches(t, patterns, "README.md"),
		"the release audit should not be selected by unrelated prose")

	aggregate := workflow.Jobs["require-checks-in-pr"]
	assert.Contains(t, aggregate.Needs, "release-graph-audit")
	require.NotEmpty(t, aggregate.Steps)
	assert.Contains(
		t,
		aggregate.Steps[0].With["job-results"],
		"${{ needs.release-graph-audit.result }}",
	)
}

// Discover the inputs the release audit pins so adding another hashed file cannot silently leave
// its release-only edits outside the pre-merge gate. The audit separately rejects missing digests.
func auditedReleaseInputPaths(t *testing.T) []string {
	t.Helper()

	contents := readRepoFile(t, "pkg/client/kubescape/release_graph_test.go")
	source, err := parser.ParseFile(token.NewFileSet(), "release_graph_test.go", contents, 0)
	require.NoError(t, err)

	var paths []string

	for _, declaration := range source.Decls {
		function, ok := declaration.(*ast.FuncDecl)
		if !ok || function.Name.Name != "auditedReleaseConfigDigests" {
			continue
		}

		ast.Inspect(function.Body, func(node ast.Node) bool {
			entry, isEntry := node.(*ast.KeyValueExpr)
			if !isEntry {
				return true
			}

			key, isString := entry.Key.(*ast.BasicLit)
			require.True(t, isString)

			path, unquoteErr := strconv.Unquote(key.Value)
			require.NoError(t, unquoteErr)

			path, _, _ = strings.Cut(path, "#")
			paths = append(paths, path)

			return false
		})
	}

	require.NotEmpty(t, paths, "release input discovery must examine the audited configuration")

	return paths
}

func TestReleaseGraphAuditPropagatesFailure(t *testing.T) {
	workflow := readCIWorkflow(t, ".github/workflows/ci.yaml")
	job, found := workflow.Jobs["release-graph-audit"]
	require.True(t, found, "release-only changes need a dependency-audit job")
	step := findHarnessStep(t, job.Steps, "🔐 Audit Shipped Dependency Graphs")
	require.NotEmpty(t, step.Run)

	const auditCommand = "go test ./pkg/client/kubescape/... -count=1"

	require.Equal(t, auditCommand, strings.TrimSpace(step.Run),
		"the workflow must run the reviewed audit command without shell wrappers")
	assert.Empty(t, step.If, "a selected audit must not skip its test step")
	assert.False(t, step.ContinueOnError)

	directory := t.TempDir()
	arguments := filepath.Join(directory, "arguments")
	writeExecutableStub(t, filepath.Join(directory, "go"),
		"#!/bin/sh\nprintf '%s\\n' \"$@\" >\"$AUDIT_ARGUMENTS\"\nexit 1\n")
	t.Setenv("PATH", directory+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("AUDIT_ARGUMENTS", arguments)
	command := exec.CommandContext(t.Context(), "bash", "-e", "-c", auditCommand)
	output, err := command.CombinedOutput()
	require.Errorf(t, err, "a failed dependency audit must fail the workflow step: %s", output)

	actual, readErr := os.ReadFile(arguments) //nolint:gosec // test-owned temporary file.
	require.NoError(t, readErr)
	assert.Contains(t, strings.Split(string(actual), "\n"), "./pkg/client/kubescape/...")
	assert.Contains(t, strings.Split(string(actual), "\n"), "-count=1",
		"release configuration changes must not replay a cached successful test")
}

func TestReleaseGraphNoticeCandidateIsReadOnlyAndHeadBound(t *testing.T) {
	t.Parallel()
	workflow := readCIWorkflow(t, ".github/workflows/ci.yaml")
	job := workflow.Jobs["release-graph-audit"]
	assert.Equal(t, map[string]string{"contents": "read"}, job.Permissions)
	checkout := findHarnessStep(t, job.Steps, "📄 Checkout")
	assert.Equal(t, false, checkout.With["persist-credentials"])
	assert.Contains(t, checkout.With["ref"], "github.event.pull_request.head.sha")

	audit := findHarnessStep(t, job.Steps, "🔐 Audit Shipped Dependency Graphs")
	assert.Equal(
		t,
		"${{ steps.notice-candidate.outputs.enabled }}",
		audit.Env["KSAIL_PRESERVE_NOTICE_CANDIDATE"],
	)
	assert.NotContains(t, audit.Env, "KSAIL_UPDATE_GO_NOTICES")
	assert.False(t, audit.ContinueOnError)

	upload := findHarnessStep(t, job.Steps, "📤 Preserve candidate Go notices")
	wantUploadCondition := "${{ always() && steps.audit.outcome == 'failure' && " +
		"steps.notice-candidate.outputs.enabled == '1' }}"
	wantArtifactName := "go-notices-candidate-${{ github.event.pull_request.head.sha }}-${{ github.run_attempt }}"

	assert.Equal(t, wantUploadCondition, upload.If)
	assert.Equal(t, wantArtifactName, upload.With["name"])
	assert.Equal(
		t,
		true,
		upload.With["include-hidden-files"],
		"the notice receipt is under .github",
	)
	assert.Equal(t, []string{
		"${{ runner.temp }}/ksail-go-licenses/notice-candidate/.github/go-notice-receipts.json",
		"${{ runner.temp }}/ksail-go-licenses/notice-candidate/notices/go/*/THIRD_PARTY_NOTICES.txt",
		"${{ runner.temp }}/ksail-go-licenses/notice-candidate/notices/go/*/manifest.json",
	}, strings.Split(strings.TrimSpace(stringValue(upload.With["path"])), "\n"))
}

func TestReleaseGraphNoticeChangeCanBeAppliedFromTheLog(t *testing.T) {
	t.Parallel()
	workflow := readCIWorkflow(t, ".github/workflows/ci.yaml")
	steps := workflow.Jobs["release-graph-audit"].Steps
	printed := findHarnessStep(t, steps, "🧾 Print the notice change for the log")
	assert.Equal(t, findHarnessStep(t, steps, "📤 Preserve candidate Go notices").If, printed.If)

	const (
		before = `set -euo pipefail
mkdir -p source/notices/go/cli source/.github candidate/notices/go/cli candidate/.github
echo old | tee source/notices/go/cli/manifest.json source/.github/go-notice-receipts.json >/dev/null
echo new | tee candidate/notices/go/cli/manifest.json candidate/.github/go-notice-receipts.json >/dev/null
echo text >candidate/notices/go/cli/THIRD_PARTY_NOTICES.txt
CANDIDATE="$PWD/candidate"
export CANDIDATE
cd source
git init -q .
git add .
git -c user.name=test -c user.email=test@example.invalid commit -qm before
(
`
		after = `
) >../log
git reset -q --hard
git clone -q . ../other
cd ../other
sed -n '/^GO-NOTICES-PACK-BEGIN$/,/^GO-NOTICES-PACK-END$/p' ../log | grep -v GO-NOTICES-PACK |
  base64 -d | git index-pack --fix-thin --stdin
$(sed -n 's/^  \(git checkout .*\)$/\1/p' ../log)
diff -r "$CANDIDATE/notices" notices
diff -r "$CANDIDATE/.github" .github
`
	)

	command := exec.CommandContext(t.Context(), "bash")
	command.Dir = t.TempDir()
	command.Stdin = strings.NewReader(before + printed.Run + after)

	command.Env = append(os.Environ(),
		"HEAD_SHA=0123456789", "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1")
	output, err := command.CombinedOutput()
	require.NoErrorf(t, err, "apply the printed change: %s", output)
}

func TestReleaseGraphNoticeCandidateSelectsExactTrustedAuthors(t *testing.T) {
	t.Parallel()
	workflow := readCIWorkflow(t, ".github/workflows/ci.yaml")
	job := workflow.Jobs["release-graph-audit"]
	selection := findHarnessStep(t, job.Steps, "Select candidate Go notice evidence")
	wantSelectionCondition := "github.event_name == 'pull_request' && " +
		"github.event.pull_request.head.repo.full_name == github.repository"
	assert.Equal(t, wantSelectionCondition, selection.If)
	assert.Equal(t, "${{ github.event.pull_request.user.login }}", selection.Env["PR_AUTHOR"])

	const expectedScript = `case "$PR_AUTHOR" in
  devantler|'botantler-1[bot]'|'botantler-2[bot]')
    printf 'enabled=1\n' >> "$GITHUB_OUTPUT"
    ;;
esac`
	require.Equal(t, expectedScript, strings.TrimSpace(selection.Run))

	for actor, enabled := range map[string]bool{
		"devantler": true, "botantler-1[bot]": true, "botantler-2[bot]": true,
		"Botantler-1[bot]": false, "botantler-2": false, "dependabot[bot]": false, "": false,
	} {
		directory, err := os.OpenRoot(t.TempDir())
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, directory.Close()) })

		output := filepath.Join(directory.Name(), "output")
		command := exec.CommandContext(t.Context(), "bash", "-e")
		command.Stdin = strings.NewReader(selection.Run)
		command.Env = []string{"GITHUB_OUTPUT=" + output, "PR_AUTHOR=" + actor}
		result, err := command.CombinedOutput()
		require.NoErrorf(t, err, "selection for %q: %s", actor, result)

		actual, err := directory.ReadFile("output")
		if !enabled {
			require.ErrorIsf(t, err, os.ErrNotExist, "unexpected candidate output for %q", actor)

			continue
		}

		require.NoError(t, err)
		assert.Equal(t, "enabled=1\n", string(actual))
	}
}

func TestGoNoticeReleaseWiringUsesExistingRequiredGuard(t *testing.T) {
	t.Parallel()
	workflow := readCIWorkflow(t, ".github/workflows/ci.yaml")
	job, found := workflow.Jobs["verify-go-archive"]
	require.True(t, found)
	assert.False(t, job.ContinueOnError)
	step := findHarnessStep(t, job.Steps, "📦 Verify Go notice release wiring")
	assert.Equal(t, "bash .github/scripts/go-notices-release.test.sh", strings.TrimSpace(step.Run))
	assert.Empty(t, step.If)
	assert.False(t, step.ContinueOnError)
	assert.Contains(t, workflow.Jobs["require-checks-in-pr"].Needs, "verify-go-archive")
}
