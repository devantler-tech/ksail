package ciharness_test

import (
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"unicode"

	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

var (
	errGoMaintenanceIdentity = errors.New(
		"go validation must remain a bare call of our shared workflow at an exact commit",
	)
	errGoMaintenanceAdmission = errors.New(
		"go validation admission must retain main and the same-repository allowlist PR boundary",
	)
	errGoMaintenanceEnvelope = errors.New(
		"go validation must preserve its existing credential envelope",
	)
	errGoMaintenanceInputs = errors.New(
		"go validation must pass only an explicit boolean signed-fix opt-out",
	)
	errGoMaintenanceRetiredInput = errors.New(
		"maintenance-default-branch is retired; maintenance runs on every main push",
	)
)

// The additional caller must preserve its narrow PR admission and sole-writer
// opt-out when maintenance is enabled on main. The callee's maintenance jobs
// hold contents:read; the existing caller envelope also serves its other checks.
func validateGoMaintenanceCaller(contents []byte) error {
	var workflow ciWorkflow

	err := yaml.Unmarshal(contents, &workflow)
	if err != nil {
		return fmt.Errorf("decode workflow: %w", err)
	}

	var caller todosWorkflow

	err = yaml.Unmarshal(contents, &caller)
	if err != nil {
		return fmt.Errorf("caller inputs or secrets must remain explicit mappings: %w", err)
	}

	err = validateGoMaintenanceIdentity(workflow, caller)
	if err != nil {
		return err
	}

	job := workflow.Jobs["ci-go"]

	const admission = "(github.event_name == 'push' && github.ref == 'refs/heads/main') || " +
		"(github.event_name == 'pull_request' && " +
		"github.event.pull_request.head.repo.full_name == github.repository && " +
		"needs.changes.outputs.govuln-allowlist == 'true')"
	if normalizeGoAdmission(job.If) != normalizeGoAdmission(admission) {
		return errGoMaintenanceAdmission
	}

	if !reflect.DeepEqual(job.Permissions, map[string]string{
		"contents":      "write",
		"issues":        "write",
		"pull-requests": "write",
		"code-quality":  "write",
		"id-token":      "write", // lets the shared Go validation reach the GitHub token broker (ADR 0020)
	}) || len(caller.Jobs["ci-go"].Secrets) != 0 {
		return errGoMaintenanceEnvelope
	}

	return validateGoMaintenanceInputs(caller.Jobs["ci-go"].With)
}

// The caller passes the signed-fix opt-out and nothing else. Maintenance runs on every main
// push without an input: the callee no longer declares maintenance-default-branch, and passing
// it would fail the call at startup.
func validateGoMaintenanceInputs(with map[string]any) error {
	if _, explicit := with["maintenance-default-branch"]; explicit {
		return errGoMaintenanceRetiredInput
	}

	if !reflect.DeepEqual(with, map[string]any{"apply-signed-fixes": false}) {
		return errGoMaintenanceInputs
	}

	return nil
}

// The callee is our own shared workflow, reviewed in devantler-tech/.github, so any commit of it
// is accepted. A tag, a branch or a short commit ID could change under the caller and is not.
var goMaintenanceCallee = regexp.MustCompile(
	`^devantler-tech/\.github/\.github/workflows/validate-go-project\.yaml@[0-9a-f]{40}$`,
)

func validateGoMaintenanceIdentity(workflow ciWorkflow, caller todosWorkflow) error {
	job, found := workflow.Jobs["ci-go"]
	if !found || !goMaintenanceCallee.MatchString(job.Uses) || len(job.Steps) != 0 ||
		caller.Jobs["ci-go"].RunsOn != "" || !reflect.DeepEqual(job.Needs, []string{"changes"}) {
		return errGoMaintenanceIdentity
	}

	return nil
}

// Normalize formatting outside literals without changing branch/event values.
func normalizeGoAdmission(expression string) string {
	var result strings.Builder

	quoted := false

	for _, char := range expression {
		if char == '\'' {
			quoted = !quoted
		}

		if quoted || !unicode.IsSpace(char) {
			result.WriteRune(char)
		}
	}

	return result.String()
}

func TestGoMaintenanceCallerUsesReadOnlyPilot(t *testing.T) {
	t.Parallel()

	require.NoError(t, validateGoMaintenanceCaller(readRepoFile(t, ".github/workflows/ci.yaml")))
}

func TestGoMaintenanceCallerAcceptsAnyCommitOfTheSharedWorkflow(t *testing.T) {
	t.Parallel()

	var document map[string]any
	require.NoError(t, yaml.Unmarshal(readRepoFile(t, ".github/workflows/ci.yaml"), &document))
	job := goMaintenanceMap(t, goMaintenanceMap(t, document, "jobs"), "ci-go")
	job["uses"] = "devantler-tech/.github/.github/workflows/validate-go-project.yaml@" +
		strings.Repeat("a", 40)
	contents, err := yaml.Marshal(document)
	require.NoError(t, err)
	require.NoError(t, validateGoMaintenanceCaller(contents))
}

func TestGoMaintenanceCallerRejectsOtherImplementations(t *testing.T) {
	t.Parallel()

	const prefix = "devantler-tech/.github/.github/workflows/validate-go-project.yaml@"

	for _, identity := range []string{
		prefix + strings.Repeat("a", 39),
		prefix + strings.Repeat("a", 41),
		prefix + strings.Repeat("g", 40),
		prefix + "v7.0.0",
		prefix + "main",
		prefix + "498fb4b",
		"other-owner/.github/.github/workflows/validate-go-project.yaml@" +
			"498fb4b11f129928d3af9a90e9c5a46f1c4dbd77",
	} {
		t.Run(identity, func(t *testing.T) {
			t.Parallel()

			var document map[string]any
			require.NoError(
				t,
				yaml.Unmarshal(readRepoFile(t, ".github/workflows/ci.yaml"), &document),
			)
			job := goMaintenanceMap(t, goMaintenanceMap(t, document, "jobs"), "ci-go")
			job["uses"] = identity
			contents, err := yaml.Marshal(document)
			require.NoError(t, err)
			require.ErrorIs(t, validateGoMaintenanceCaller(contents), errGoMaintenanceIdentity)
		})
	}
}

type goMaintenanceMutation struct {
	name   string
	mutate func(*testing.T, map[string]any)
	want   string
}

func goMaintenanceIdentityMutations() []goMaintenanceMutation {
	return []goMaintenanceMutation{
		{"runner introduced", func(t *testing.T, job map[string]any) {
			t.Helper()

			job["runs-on"] = "ubuntu-latest"
		}, "bare call of our shared workflow"},
		{"dependency removed", func(t *testing.T, job map[string]any) {
			t.Helper()

			delete(job, "needs")
		}, "bare call of our shared workflow"},
		{"dependency added", func(t *testing.T, job map[string]any) {
			t.Helper()

			job["needs"] = []any{"changes", "ci"}
		}, "bare call of our shared workflow"},
	}
}

func goMaintenanceAdmissionMutations() []goMaintenanceMutation {
	return []goMaintenanceMutation{
		{"main ref removed", func(t *testing.T, job map[string]any) {
			t.Helper()

			job["if"] = strings.Replace(
				goMaintenanceString(t, job, "if"),
				" && github.ref == 'refs/heads/main'",
				"",
				1,
			)
		}, "admission"},
		{"fork restriction removed", func(t *testing.T, job map[string]any) {
			t.Helper()

			job["if"] = strings.Replace(goMaintenanceString(t, job, "if"),
				"&& github.event.pull_request.head.repo.full_name == github.repository", "", 1)
		}, "admission"},
		{"PR selection broadened", func(t *testing.T, job map[string]any) {
			t.Helper()

			job["if"] = strings.Replace(
				goMaintenanceString(t, job, "if"),
				"govuln-allowlist",
				"code",
				1,
			)
		}, "admission"},
		{"dispatch replaces push", func(t *testing.T, job map[string]any) {
			t.Helper()

			job["if"] = strings.Replace(
				goMaintenanceString(t, job, "if"),
				"'push'",
				"'workflow_dispatch'",
				1,
			)
		}, "admission"},
		{"unconditional admission", func(t *testing.T, job map[string]any) {
			t.Helper()

			job["if"] = goMaintenanceString(t, job, "if") + " || true"
		}, "admission"},
		{"literal branch whitespace changed", func(t *testing.T, job map[string]any) {
			t.Helper()

			job["if"] = strings.Replace(
				goMaintenanceString(t, job, "if"),
				"refs/heads/main",
				"refs/heads/ main",
				1,
			)
		}, "admission"},
	}
}

func goMaintenanceInputMutations() []goMaintenanceMutation {
	return []goMaintenanceMutation{
		{"retired maintenance input passed", func(t *testing.T, job map[string]any) {
			t.Helper()

			goMaintenanceMap(t, job, "with")["maintenance-default-branch"] = true
		}, "maintenance-default-branch is retired"},
		{"retired maintenance input disabled", func(t *testing.T, job map[string]any) {
			t.Helper()

			goMaintenanceMap(t, job, "with")["maintenance-default-branch"] = false
		}, "maintenance-default-branch is retired"},
		{"unknown input added", func(t *testing.T, job map[string]any) {
			t.Helper()

			goMaintenanceMap(t, job, "with")["extra"] = "value"
		}, "signed-fix opt-out"},
	}
}

func goMaintenanceSignedFixMutations() []goMaintenanceMutation {
	return []goMaintenanceMutation{
		{"signed fixes omitted", func(t *testing.T, job map[string]any) {
			t.Helper()

			delete(goMaintenanceMap(t, job, "with"), "apply-signed-fixes")
		}, "signed-fix opt-out"},
		{"signed fixes enabled", func(t *testing.T, job map[string]any) {
			t.Helper()

			goMaintenanceMap(t, job, "with")["apply-signed-fixes"] = true
		}, "signed-fix opt-out"},
		{"signed fixes string", func(t *testing.T, job map[string]any) {
			t.Helper()

			goMaintenanceMap(t, job, "with")["apply-signed-fixes"] = "false"
		}, "signed-fix opt-out"},
	}
}

func goMaintenanceEnvelopeMutations() []goMaintenanceMutation {
	return []goMaintenanceMutation{
		{"new actions write grant", func(t *testing.T, job map[string]any) {
			t.Helper()

			goMaintenanceMap(t, job, "permissions")["actions"] = "write"
		}, "credential envelope"},
		{"new secret", func(t *testing.T, job map[string]any) {
			t.Helper()

			job["secrets"] = map[string]any{"EXTRA": "${{ secrets.EXTRA }}"}
		}, "credential envelope"},
		{"retired App key passed", func(t *testing.T, job map[string]any) {
			t.Helper()

			job["secrets"] = map[string]any{"APP_PRIVATE_KEY": "${{ secrets.APP_PRIVATE_KEY }}"}
		}, "credential envelope"},
		{"broker identity grant removed", func(t *testing.T, job map[string]any) {
			t.Helper()

			delete(goMaintenanceMap(t, job, "permissions"), "id-token")
		}, "credential envelope"},
		{"inherited secrets", func(t *testing.T, job map[string]any) {
			t.Helper()

			job["secrets"] = "inherit"
		}, "explicit mappings"},
		{"different implementation", func(t *testing.T, job map[string]any) {
			t.Helper()

			job["uses"] = strings.Replace(
				goMaintenanceString(t, job, "uses"),
				"validate-go-project",
				"validate-node-project",
				1,
			)
		}, "bare call of our shared workflow"},
		{"local execution added", func(t *testing.T, job map[string]any) {
			t.Helper()

			job["steps"] = []any{map[string]any{"run": "true"}}
		}, "bare call of our shared workflow"},
	}
}

func TestGoMaintenanceCallerRejectsBoundaryWidening(t *testing.T) {
	t.Parallel()

	contents := readRepoFile(t, ".github/workflows/ci.yaml")

	cases := append(goMaintenanceAdmissionMutations(), goMaintenanceInputMutations()...)
	cases = append(cases, goMaintenanceSignedFixMutations()...)
	cases = append(cases, goMaintenanceEnvelopeMutations()...)
	cases = append(cases, goMaintenanceIdentityMutations()...)

	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			var document map[string]any
			require.NoError(t, yaml.Unmarshal(contents, &document))
			job := goMaintenanceMap(t, goMaintenanceMap(t, document, "jobs"), "ci-go")
			before, err := yaml.Marshal(job)
			require.NoError(t, err)
			test.mutate(t, job)
			after, err := yaml.Marshal(job)
			require.NoError(t, err)
			require.NotEqual(
				t,
				string(before),
				string(after),
				"mutation must actually change the caller",
			)

			mutant, err := yaml.Marshal(document)
			require.NoError(t, err)
			require.ErrorContains(t, validateGoMaintenanceCaller(mutant), test.want)
		})
	}
}

func TestGoMaintenanceCallerAcceptsFormatting(t *testing.T) {
	t.Parallel()

	var document map[string]any
	require.NoError(t, yaml.Unmarshal(readRepoFile(t, ".github/workflows/ci.yaml"), &document))
	job := goMaintenanceMap(t, goMaintenanceMap(t, document, "jobs"), "ci-go")
	job["if"] = "\n\t" + strings.ReplaceAll(goMaintenanceString(t, job, "if"), "&&", "\n && \t")
	formatted, err := yaml.Marshal(document)
	require.NoError(t, err)
	require.NoError(t, validateGoMaintenanceCaller(formatted))
}

func goMaintenanceMap(t *testing.T, values map[string]any, key string) map[string]any {
	t.Helper()

	value, ok := values[key].(map[string]any)
	require.True(t, ok, "%s must be a mapping", key)

	return value
}

func goMaintenanceString(t *testing.T, values map[string]any, key string) string {
	t.Helper()

	value, ok := values[key].(string)
	require.True(t, ok, "%s must be a string", key)

	return value
}
