package ciharness_test

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"unicode"

	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

var (
	errGoMaintenanceIdentity = errors.New(
		"go validation must remain the reviewed bare reusable call",
	)
	errGoMaintenanceAdmission = errors.New(
		"go validation admission must retain main and the same-repository allowlist PR boundary",
	)
	errGoMaintenanceEnvelope = errors.New(
		"go validation must preserve its existing credential envelope",
	)
	errGoMaintenanceInputs = errors.New(
		"go maintenance must be enabled with an explicit boolean signed-fix opt-out",
	)
	errGoMaintenanceRetiredInput = errors.New(
		"maintenance-default-branch is retired at this reviewed callee; maintenance runs on every main push",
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

	return validateGoMaintenanceInputs(job.Uses, caller.Jobs["ci-go"].With)
}

// The caller passes an explicit signed-fix opt-out and enables maintenance on every
// reviewed revision that still declares the input. v19.0.8 defaults it on, so omission
// is admitted there; the retired-input revision no longer declares it, and passing it
// would fail the call at startup.
func validateGoMaintenanceInputs(uses string, with map[string]any) error {
	inputs := map[string]any{"apply-signed-fixes": false}

	_, explicit := with["maintenance-default-branch"]

	switch {
	case slices.Contains([]string{
		goMaintenanceInputRetiredRevision, goMaintenanceInputPreviousRevision,
		goMaintenanceInputLatestRevision, goMaintenanceInputDiagnosticsRevision,
		goMaintenanceInputHeadroomRevision, goMaintenanceInputSignedFixPinRevision,
		goMaintenanceInputScannerRetryRevision, goMaintenanceInputLintHeadroomRevision,
		goMaintenanceInputSetupGoRevision, goMaintenanceInputRunnerHardeningRevision,
		goMaintenanceInputBrokerSignerRevision,
		goMaintenanceInputRetiredSecretRevision, goMaintenanceInputScannerDeadlineRevision,
		goMaintenanceInputReleaseEgressRevision, goMaintenanceInputArmRunnerRevision,
	}, uses):
		if explicit {
			return errGoMaintenanceRetiredInput
		}
	case uses != goMaintenanceInputDefaultRevision || explicit:
		inputs["maintenance-default-branch"] = true
	}

	if !reflect.DeepEqual(with, inputs) {
		return errGoMaintenanceInputs
	}

	return nil
}

func validateGoMaintenanceIdentity(workflow ciWorkflow, caller todosWorkflow) error {
	const prefix = "devantler-tech/.github/.github/workflows/validate-go-project.yaml@"

	job, found := workflow.Jobs["ci-go"]
	// Reviewed catalogue revisions preserve the read-only maintenance boundary.
	// One adds opt-in disk measurements and capacity-based cleanup; the latest pins the
	// linter to the Go toolchain setup-go installed and moves the signed-fix pins. The
	// v7.9.4 release only separates module and compilation caches; maintenance
	// admission, every job permission and all signed-fix pins remain unchanged. This
	// caller keeps their defaults and still explicitly disables signed-fix jobs.
	// The v7.10.4 release moves the linter to golangci-lint v2.14.0, resolves the
	// module directory itself and adds a database service that stays off unless a
	// module opts in. Maintenance admission and every job permission are unchanged;
	// the signed-fix pins move to v7.10.3, and this caller still disables those jobs.
	// The v7.11.0 release updates runner hardening and the disabled signed-fix
	// callees. Maintenance admission, permissions and caller inputs are unchanged.
	// The v7.12.3 release contains the identical Go validation workflow blob as
	// v7.11.0; its release, cleanup and repository-configuration changes are separate.
	// The v7.24.0 release changes only the disabled signed-fix callee pins, to v7.23.1.
	// The v14.0.5 release adds job timeouts, updates runner hardening, adds an opt-in
	// disk-cleanup receipt and moves the disabled signed-fix callee pins to v14.0.0.
	// Maintenance admission, permissions, secrets and caller inputs are unchanged.
	// The v19.0.5 release binds helper actions to the callee's own source, gives
	// golangci-lint bounded setup/cleanup headroom, and shares the restored module
	// cache with MegaLinter. Its interface and helper implementations are unchanged;
	// the hosted Linux runners meet the new 2.336.0 minimum. Signed fixes stay off.
	// v19.0.8 adds cache-match guards and allows the read-only main lint reader
	// to restore a compatible archive. Test remains the sole exact-key writer.
	// Its verified default-on maintenance can replace the caller's explicit true;
	// omission is admitted only for this exact reviewed release below.
	// v20.1.0 retires that input: maintenance runs on every main push, which is what
	// this caller already inherited by omission. It also adds Test storage observation
	// that stays off for this caller (it runs only for an input-free direct run of a
	// module that declares it), updates runner hardening to v2.22.3 and moves the
	// disabled signed-fix callee pins to v20.0.8. Admission, permissions, secrets and
	// the signed-fix opt-out are unchanged.
	// v20.1.10 adds an opt-in bounded test scheduler that stays off for this caller (it
	// passes no parallelism input and the module declares no .go-test-execution.json),
	// routes the go command's work directory to the runner disk, and moves the disabled
	// signed-fix callee pins to v20.1.6. Admission, permissions, secrets and the signed-fix
	// opt-out are unchanged, and it still declares no maintenance-default-branch input.
	// v20.1.17 only moves the MegaLinter Go flavor from v10.1.0 to v10.2.0 and the disabled
	// signed-fix callee pins to v20.1.12, whose apply-signed-fixes workflow is byte-identical
	// to v20.1.6. Inputs, admission, permissions, secrets and the signed-fix opt-out are
	// unchanged, and it still declares no maintenance-default-branch input.
	// v20.1.18 only moves the disabled signed-fix callee pins to v20.1.17, whose
	// apply-signed-fixes workflow is byte-identical to v20.1.12. Inputs, admission,
	// permissions, secrets and the signed-fix opt-out are unchanged.
	// v21.6.3 supplies bounded module downloads and scan resource diagnostics. Its
	// interface, job admission, permissions and secrets match v20.1.18; runner hardening
	// and the disabled signed-fix callees move, and this caller keeps signed fixes off.
	// v21.7.2 adds bounded scanner swap preparation and retirement. Its caller inputs,
	// admission, permissions, secrets and signed-fix opt-out remain unchanged.
	// v21.7.3 only moves the disabled signed-fix callee pins from v21.3.1 to v21.7.2. Inputs,
	// admission, permissions, secrets and the signed-fix opt-out are unchanged.
	// v21.12.3 prepares scanner state once and reuses it on timeout retry. The caller contract
	// remains the same, and the updated signed-fix callees stay disabled.
	// v22.0.0 gives the lint job 40 minutes and a soft Go heap target for cold-cache analyses,
	// and moves the disabled signed-fix callee pins to v21.12.3. Its inputs, admission,
	// permissions, secrets and the signed-fix opt-out are unchanged.
	// v22.3.0 only moves setup-go to v7.1.0 and the disabled signed-fix callee pins
	// to v22.0.5. Its inputs, admission, permissions, secrets and the signed-fix
	// opt-out are unchanged.
	// v22.7.4 moves runner hardening to v2.23.0 and the disabled signed-fix callees
	// to v22.7.3. The inputs, admission and credential envelope are unchanged.
	// v22.10.0 changes only the three signed-fix jobs, which this caller keeps off: they mint from
	// the GitHub token broker and take no App key, so the caller passes no secret. Every caller
	// must grant id-token: write, which this one already does.
	// v23.6.0 drops the retired, unused APP_PRIVATE_KEY secret declaration, which this caller never
	// passed, and moves the disabled signed-fix callee pins to v22.10.1, whose apply-signed-fixes
	// workflow is byte-identical. Inputs, admission, permissions and the opt-out are unchanged.
	// v23.14.1 gives the vulnerability scanner 30 minutes and moves the disabled signed-fix
	// callee pins to v23.14.0. Caller inputs, admission, permissions and the opt-out are
	// unchanged.
	// v25.0.0 only updates the three signed-fix callee pins in this workflow.
	// This caller still keeps those jobs off and passes the same inputs and permissions.
	// v26.22.2 runs the short jobs on Arm64 for public repositories and Build and Dead Code on
	// Ubuntu 26.04, stops one test package after 20 minutes instead of 10, and keeps the runner's
	// toolchains when 64 GiB is free. It adds two jobs that never run for this caller: the
	// zero-findings check needs an input-free direct run, and the signed-commit check needs signed
	// fixes. Input names, admission, permissions and the opt-out are unchanged.
	// The v26.24.0 workflow is byte-identical to v26.22.2, so it replaces that revision here.
	// Keep explicit reviewed identities: a syntactically valid SHA alone is insufficient.
	reviewed := slices.Contains([]string{
		prefix + "0600006235510307a04efebcac1ac1f363f5f862",
		prefix + "498fb4b11f129928d3af9a90e9c5a46f1c4dbd77",
		prefix + "2fa404276b0ce5c0527683b080e39045045c4e42",
		prefix + "ef34177c48310d4e8d6605233cb7218b926dcc55",
		prefix + "fca583ac795d56928c5b542944b6e0963ea1e270",
		prefix + "8d3327fe87f216d6e107941de4ce1ae019294cea",
		prefix + "cd706d2309d8c4f192f02c902214c6bd1b5a8e69",
		prefix + "8ed2071ebe18864b8b86efe0f6b1df8d73d2a6ab",
		prefix + "226e6e7e5f3609868eb96a6a26f6dc293c88ba30",
		prefix + "61693f6ef2740f113ecd2a4ae01840557abe44e8",
		prefix + "eec706368bdc0114c010afea778bf5efb17ced23",
		prefix + "8e2dfbd3f9249b76b58234189ccbbae98d11b32b",
		prefix + "af042c540ce8db4d64add98c34b5c57691e0e812",
		prefix + "0966f4b015e85ef14be37411d424a7028a858550",
		prefix + "522038c41420f0c9508a586cb944eda995ad0068",
		prefix + "15372ea4ee3a0bd5b0a41a18105859691737df01",
		prefix + "1a0eb6f18b88a7816b91cbf692b8ad8ea9a08123",
		prefix + "9ba573406426900207a3b5afeebe16f2d89ca751",
		prefix + "ac1f346773da6f47444c283927fb1ce31187fe21",
		prefix + "d70d50665465117f01104313e53057374a96a1a3",
		prefix + "cc156a3693019fdbe9817c46f1a91cd50a124695",
		goMaintenanceInputScannerRetryRevision,
		goMaintenanceInputLintHeadroomRevision,
		goMaintenanceInputSetupGoRevision,
		goMaintenanceInputRunnerHardeningRevision,
		goMaintenanceInputBrokerSignerRevision,
		goMaintenanceInputRetiredSecretRevision,
		goMaintenanceInputScannerDeadlineRevision,
		goMaintenanceInputReleaseEgressRevision,
		goMaintenanceInputArmRunnerRevision,
	}, job.Uses)
	if !found || !reviewed || len(job.Steps) != 0 ||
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

func TestGoMaintenanceCallerAcceptsReleasedCacheReaderDefaults(t *testing.T) {
	t.Parallel()

	var document map[string]any
	require.NoError(t, yaml.Unmarshal(readRepoFile(t, ".github/workflows/ci.yaml"), &document))
	job := goMaintenanceMap(t, goMaintenanceMap(t, document, "jobs"), "ci-go")
	job["uses"] = "devantler-tech/.github/.github/workflows/validate-go-project.yaml@" +
		"0966f4b015e85ef14be37411d424a7028a858550"
	delete(goMaintenanceMap(t, job, "with"), "maintenance-default-branch")

	contents, err := yaml.Marshal(document)
	require.NoError(t, err)
	require.NoError(t, validateGoMaintenanceCaller(contents))
}

func TestGoMaintenanceCallerAcceptsReviewedReleaseRevisions(t *testing.T) {
	t.Parallel()

	for _, revision := range []string{
		"0600006235510307a04efebcac1ac1f363f5f862",
		"498fb4b11f129928d3af9a90e9c5a46f1c4dbd77",
		"2fa404276b0ce5c0527683b080e39045045c4e42",
		"ef34177c48310d4e8d6605233cb7218b926dcc55",
		"fca583ac795d56928c5b542944b6e0963ea1e270",
		"8d3327fe87f216d6e107941de4ce1ae019294cea",
		"cd706d2309d8c4f192f02c902214c6bd1b5a8e69",
		"8ed2071ebe18864b8b86efe0f6b1df8d73d2a6ab",
		"226e6e7e5f3609868eb96a6a26f6dc293c88ba30",
		"61693f6ef2740f113ecd2a4ae01840557abe44e8",
		"eec706368bdc0114c010afea778bf5efb17ced23",
		"8e2dfbd3f9249b76b58234189ccbbae98d11b32b",
		"af042c540ce8db4d64add98c34b5c57691e0e812",
		"0966f4b015e85ef14be37411d424a7028a858550",
	} {
		t.Run(revision, func(t *testing.T) {
			t.Parallel()

			var document map[string]any
			require.NoError(
				t,
				yaml.Unmarshal(readRepoFile(t, ".github/workflows/ci.yaml"), &document),
			)
			job := goMaintenanceMap(t, goMaintenanceMap(t, document, "jobs"), "ci-go")
			job["uses"] = "devantler-tech/.github/.github/workflows/validate-go-project.yaml@" + revision
			// Older reviewed revisions retain their explicit maintenance contract.
			goMaintenanceMap(t, job, "with")["maintenance-default-branch"] = true
			contents, err := yaml.Marshal(document)
			require.NoError(t, err)
			require.NoError(t, validateGoMaintenanceCaller(contents))
		})
	}
}

func TestGoMaintenanceCallerRejectsUnreviewedImplementations(t *testing.T) {
	t.Parallel()

	const prefix = "devantler-tech/.github/.github/workflows/validate-go-project.yaml@"

	for _, identity := range []string{
		prefix + strings.Repeat("a", 40),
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

const (
	// The last reviewed revision that still declares maintenance-default-branch (default on).
	goMaintenanceInputDefaultRevision = "devantler-tech/.github/.github/workflows/validate-go-project.yaml@" +
		"0966f4b015e85ef14be37411d424a7028a858550"
	// The reviewed revision that no longer declares maintenance-default-branch.
	goMaintenanceInputRetiredRevision = "devantler-tech/.github/.github/workflows/validate-go-project.yaml@" +
		"522038c41420f0c9508a586cb944eda995ad0068"
	// The previous reviewed revision; it also declares no maintenance-default-branch.
	goMaintenanceInputPreviousRevision = "devantler-tech/.github/.github/workflows/validate-go-project.yaml@" +
		"1a0eb6f18b88a7816b91cbf692b8ad8ea9a08123"
	// The reviewed v20.1.18 revision; it declares no maintenance-default-branch.
	goMaintenanceInputLatestRevision = "devantler-tech/.github/.github/workflows/validate-go-project.yaml@" +
		"9ba573406426900207a3b5afeebe16f2d89ca751"
	// The resource-diagnostics revision retains the retired-input contract.
	goMaintenanceInputDiagnosticsRevision = "devantler-tech/.github/.github/workflows/validate-go-project.yaml@" +
		"ac1f346773da6f47444c283927fb1ce31187fe21"
	// The bounded scanner headroom revision retains the retired-input contract.
	goMaintenanceInputHeadroomRevision = "devantler-tech/.github/.github/workflows/validate-go-project.yaml@" +
		"d70d50665465117f01104313e53057374a96a1a3"
	// The v21.7.3 revision only moves disabled signed-fix callee pins; it keeps the
	// retired-input contract.
	goMaintenanceInputSignedFixPinRevision = "devantler-tech/.github/.github/workflows/validate-go-project.yaml@" +
		"cc156a3693019fdbe9817c46f1a91cd50a124695"
	// The scanner retry revision retains the retired-input contract.
	goMaintenanceInputScannerRetryRevision = "devantler-tech/.github/.github/workflows/validate-go-project.yaml@" +
		"711337ea623e44536204b40fff5278166aa64ffa"
	// The v22.0.0 lint headroom revision retains the retired-input contract.
	goMaintenanceInputLintHeadroomRevision = "devantler-tech/.github/.github/workflows/validate-go-project.yaml@" +
		"cd371c6003deca3a3b417b783da73e05b4bf690f"
	// The v22.3.0 setup-go revision retains the retired-input contract.
	goMaintenanceInputSetupGoRevision = "devantler-tech/.github/.github/workflows/validate-go-project.yaml@" +
		"946fff9cb37042f4c26c3342665727e28bd66c01"
	goMaintenanceInputRunnerHardeningRevision = "devantler-tech/.github/.github/workflows/validate-go-project.yaml@" +
		"61d8f70f25d7d5deb8bd914136b329b5a59ff43b"
	// The v22.10.0 broker signer revision retains the retired-input contract.
	goMaintenanceInputBrokerSignerRevision = "devantler-tech/.github/.github/workflows/validate-go-project.yaml@" +
		"6b3ada42edc356f738823b9ebeec3353f5acced3"
	// The v23.6.0 retired-secret revision retains the retired-input contract.
	goMaintenanceInputRetiredSecretRevision = "devantler-tech/.github/.github/workflows/validate-go-project.yaml@" +
		"55732fd328b94359b1216357b78bb01a05819b59"
	// The v23.14.1 scanner deadline revision retains the retired-input contract.
	goMaintenanceInputScannerDeadlineRevision = "devantler-tech/.github/.github/workflows/validate-go-project.yaml@" +
		"b4ff29fda61d656696313cbd5d4c1cda7af0864d"
	goMaintenanceInputReleaseEgressRevision = "devantler-tech/.github/.github/workflows/validate-go-project.yaml@" +
		"1bae941c20a0ac15bd0ac87ef55be742e3101c56"
	// The v26.24.0 Arm64 runner revision retains the retired-input contract.
	goMaintenanceInputArmRunnerRevision = "devantler-tech/.github/.github/workflows/validate-go-project.yaml@" +
		"48aa13607b8e543312569ddace43968cf0dd2715"
)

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
		}, "reviewed bare reusable call"},
		{"dependency removed", func(t *testing.T, job map[string]any) {
			t.Helper()

			delete(job, "needs")
		}, "reviewed bare reusable call"},
		{"dependency added", func(t *testing.T, job map[string]any) {
			t.Helper()

			job["needs"] = []any{"changes", "ci"}
		}, "reviewed bare reusable call"},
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
		{"unreviewed maintenance default", func(t *testing.T, job map[string]any) {
			t.Helper()

			job["uses"] = "devantler-tech/.github/.github/workflows/validate-go-project.yaml@" +
				"0600006235510307a04efebcac1ac1f363f5f862"
			delete(goMaintenanceMap(t, job, "with"), "maintenance-default-branch")
		}, "maintenance must be enabled"},
		{"maintenance disabled", func(t *testing.T, job map[string]any) {
			t.Helper()

			job["uses"] = goMaintenanceInputDefaultRevision
			goMaintenanceMap(t, job, "with")["maintenance-default-branch"] = false
		}, "maintenance must be enabled"},
		{"maintenance string", func(t *testing.T, job map[string]any) {
			t.Helper()

			job["uses"] = goMaintenanceInputDefaultRevision
			goMaintenanceMap(t, job, "with")["maintenance-default-branch"] = "true"
		}, "maintenance must be enabled"},
	}
}

// goMaintenanceRetiredInputMutations passes the retired maintenance input at
// each reviewed revision that no longer accepts it.
func goMaintenanceRetiredInputMutations() []goMaintenanceMutation {
	revisions := []struct{ name, uses string }{
		{"retired maintenance input passed", goMaintenanceInputRetiredRevision},
		{"retired input passed at latest revision", goMaintenanceInputLatestRevision},
		{"retired input at headroom revision", goMaintenanceInputHeadroomRevision},
		{"retired input at signed-fix pin revision", goMaintenanceInputSignedFixPinRevision},
		{"retired input at scanner retry revision", goMaintenanceInputScannerRetryRevision},
		{"retired input at lint headroom revision", goMaintenanceInputLintHeadroomRevision},
		{"retired input at setup-go revision", goMaintenanceInputSetupGoRevision},
		{"retired input at broker signer revision", goMaintenanceInputBrokerSignerRevision},
		{"retired input at scanner deadline revision", goMaintenanceInputScannerDeadlineRevision},
		{"retired input at release egress revision", goMaintenanceInputReleaseEgressRevision},
		{"retired input at Arm64 runner revision", goMaintenanceInputArmRunnerRevision},
	}

	mutations := make([]goMaintenanceMutation, 0, len(revisions))

	for _, revision := range revisions {
		mutations = append(mutations, goMaintenanceMutation{
			revision.name,
			func(t *testing.T, job map[string]any) {
				t.Helper()

				job["uses"] = revision.uses
				goMaintenanceMap(t, job, "with")["maintenance-default-branch"] = true
			},
			"maintenance-default-branch is retired",
		})
	}

	return mutations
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
		}, "reviewed bare reusable call"},
		{"local execution added", func(t *testing.T, job map[string]any) {
			t.Helper()

			job["steps"] = []any{map[string]any{"run": "true"}}
		}, "reviewed bare reusable call"},
	}
}

func TestGoMaintenanceCallerRejectsBoundaryWidening(t *testing.T) {
	t.Parallel()

	contents := readRepoFile(t, ".github/workflows/ci.yaml")

	cases := append(goMaintenanceAdmissionMutations(), goMaintenanceInputMutations()...)
	cases = append(cases, goMaintenanceRetiredInputMutations()...)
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
