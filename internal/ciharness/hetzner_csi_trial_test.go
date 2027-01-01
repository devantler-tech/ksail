package ciharness_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHetznerCSIProbeRunsBeforeCleanup(t *testing.T) {
	t.Parallel()

	const (
		flag               = "HETZNER_CSI_STORAGE_TEST"
		check              = "🧪 Verify Hetzner CSI storage"
		nestedStorageInput = "cleanup-nested-storage"
	)

	action := readCompositeAction(t, systemTestActionPath)
	require.NotContains(t, action.Inputs, "test-hetzner-csi-storage",
		"an unrelated provider test must not change the pinned diagnostics input contract")
	step := findHarnessStep(t, action.Runs.Steps, check)
	assert.Contains(t, step.If, "env."+flag+" == 'true'")
	assert.Contains(t, step.Run, "verify-hetzner-csi-storage.sh")

	create := harnessStepIndex(t, action.Runs.Steps, "🧪 ksail cluster create")
	verify := harnessStepIndex(t, action.Runs.Steps, check)
	diagnostics := harnessStepIndex(t, action.Runs.Steps, saveDiagnosticsStepName)
	assert.Less(t, create, verify)
	assert.Less(t, verify, diagnostics)

	workflow := readCIWorkflow(t, ".github/workflows/system-test-hetzner.yaml")
	job, found := workflow.Jobs["system-test"]
	require.True(t, found)
	caller := findHarnessStep(t, job.Steps, "🧪 Run KSail System Test")
	assert.Contains(t, caller.Env[flag], "inputs.verify_csi_storage")

	cleanup := workflow.Jobs["cleanup"]
	dispatch := findHarnessStep(t, cleanup.Steps, "🧹 Cleanup Hetzner resources (dispatch)")
	assert.Equal(t, "${{ always() }}", dispatch.If)
	assert.Equal(t, "$/.github/actions/cleanup-hetzner", dispatch.Uses)
	assert.Contains(t, dispatch.With["cleanup-csi-storage"], "inputs.verify_csi_storage")
	assert.Equal(t,
		"${{ needs.verify-project-free.result == 'success' && "+
			"(github.event_name == 'schedule' || inputs.nested_provider_trial) && 'true' || 'false' }}",
		dispatch.With[nestedStorageInput])
	assert.Equal(t, "${{ secrets.HCLOUD_TOKEN }}", dispatch.Env["HCLOUD_TOKEN"])
	assert.Equal(t, len(cleanup.Steps)-2, harnessStepIndex(t, cleanup.Steps, dispatch.Name))

	nestedOptIns := 0

	for _, step := range cleanup.Steps {
		if step.Name != dispatch.Name {
			assert.NotContains(t, step.With, "cleanup-csi-storage")
		}

		if _, enabled := step.With[nestedStorageInput]; enabled {
			nestedOptIns++

			assert.Equal(t, dispatch.Name, step.Name)
		}

		assert.NotContains(t, step.Run, "cleanup-nested")
	}

	assert.Equal(t, 1, nestedOptIns)
}

func TestHetznerCSIFallbackRunsAfterClusterCleanupFails(t *testing.T) {
	t.Parallel()

	action := readCompositeAction(t, ".github/actions/cleanup-hetzner/action.yaml")
	require.Equal(t, "false", action.Inputs["cleanup-csi-storage"].Default)
	require.Equal(t, "false", action.Inputs["cleanup-nested-storage"].Default)

	step := findHarnessStep(t, action.Runs.Steps, "🧹 Cleanup all KSail-owned Hetzner resources")
	require.Equal(t, "always()", step.If)
	require.Equal(t, "${{ inputs.cleanup-csi-storage }}", step.Env["CLEANUP_CSI_STORAGE"])
	require.Equal(t, "${{ inputs.cleanup-nested-storage }}", step.Env["CLEANUP_NESTED_STORAGE"])

	for _, trial := range []struct {
		name        string
		smoke       string
		nested      string
		expectTrace string
	}{
		{name: "smoke only", smoke: "true", nested: "false", expectTrace: "cluster\nvolume cleanup\n"},
		{name: "nested only", smoke: "false", nested: "true", expectTrace: "cluster\nvolume cleanup-nested\n"},
		{name: "both", smoke: "true", nested: "true", expectTrace: "cluster\nvolume cleanup\nvolume cleanup-nested\n"},
	} {
		t.Run(trial.name, func(t *testing.T) {
			t.Parallel()

			assertHetznerCSIFallbackCalls(t, step.Run, trial.smoke, trial.nested, trial.expectTrace)
		})
	}
}

func assertHetznerCSIFallbackCalls(t *testing.T, script, smoke, nested, expectTrace string) {
	t.Helper()

	temp := t.TempDir()
	files, err := os.OpenRoot(temp)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, files.Close()) })

	require.NoError(t, files.Mkdir("cleanup-hetzner", 0o700))
	require.NoError(t, files.Mkdir("ksail-system-test", 0o700))
	require.NoError(t, files.WriteFile("cleanup-step.sh", []byte(script), 0o600))
	require.NoError(t, files.WriteFile("cleanup-hetzner/cleanup-hetzner.sh",
		[]byte("echo cluster >> calls\nexit 7\n"), 0o600))
	require.NoError(t, files.WriteFile("ksail-system-test/verify-hetzner-csi-storage.sh",
		[]byte("echo \"volume $1\" >> calls\n"), 0o600))
	writeExecutableStub(t, filepath.Join(temp, "timeout"), "#!/bin/sh\nshift 3\nexec \"$@\"\n")

	command := exec.CommandContext(t.Context(), "bash", "cleanup-step.sh")
	command.Dir = temp
	command.Env = append(os.Environ(),
		"GITHUB_ACTION_PATH="+filepath.Join(temp, "cleanup-hetzner"),
		"PATH="+temp+string(os.PathListSeparator)+os.Getenv("PATH"),
		"CLEANUP_CSI_STORAGE="+smoke,
		"CLEANUP_NESTED_STORAGE="+nested,
	)
	output, err := command.CombinedOutput()

	var failure *exec.ExitError

	require.ErrorAsf(t, err, &failure, "%s", output)
	assert.Equal(t, 7, failure.ExitCode())

	trace, err := files.ReadFile("calls")
	require.NoError(t, err)
	assert.Equal(t, expectTrace, string(trace))
}

const hetznerCSIProbeKubectl = `#!/usr/bin/env bash
set -euo pipefail
printf '%s\n' "$*" >>"$KUBE_CALLS"
case "$*" in
  *"rollout status deployment/hcloud-csi-controller "*) ;;
  *"get deployment/hcloud-csi-controller "*) printf '2/2' ;;
  *"get storageclass hcloud-volumes "*) printf 'csi.hetzner.cloud/Delete' ;;
  "create namespace ksail-hetzner-csi-42 "*) ;;
  *"wait --for=create serviceaccount/default "*) [[ "$KUBE_MODE" != waiting-for-account ]] ;;
  *"apply --request-timeout=15s -f -"*) cat >"$KUBE_MANIFEST" ;;
  *"wait --for=jsonpath={.status.phase}=Bound pvc/ksail-csi-smoke "*) [[ "$KUBE_MODE" != unbound ]] ;;
  *"get pvc/ksail-csi-smoke "*) printf 'pvc-test-volume' ;;
  "delete namespace ksail-hetzner-csi-42 "*) ;;
  "wait --for=delete pv/pvc-test-volume "*) [[ "$KUBE_MODE" != leaked ]] ;;
  *) exit 99 ;;
esac
`

func TestHetznerCSIProbeRequiresBindingAndDeletesItsNamespace(t *testing.T) {
	t.Parallel()

	const script = ".github/actions/ksail-system-test/verify-hetzner-csi-storage.sh"

	root := repositoryRootForSchematicTrial(t)

	for _, mode := range []string{"bound", "unbound", "leaked", "waiting-for-account"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()

			temp := t.TempDir()
			files, err := os.OpenRoot(temp)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, files.Close()) })
			writeExecutableStub(t, filepath.Join(temp, "kubectl"), hetznerCSIProbeKubectl)

			command := exec.CommandContext(t.Context(), "bash", script)
			command.Dir = root

			command.Env = append(os.Environ(),
				"PATH="+temp+string(os.PathListSeparator)+os.Getenv("PATH"),
				"KUBE_CALLS="+filepath.Join(temp, "calls"),
				"KUBE_MANIFEST="+filepath.Join(temp, "resources"),
				"KUBE_MODE="+mode,
				"GITHUB_RUN_ID=42",
				"GITHUB_RUN_ATTEMPT=1",
			)

			out, err := command.CombinedOutput()
			if mode == "bound" {
				require.NoError(t, err, "%s", out)
			} else {
				require.Error(t, err, "%s", out)
			}

			assertHetznerCSIProbeEffects(t, files, mode)
		})
	}
}

func assertHetznerCSIProbeEffects(t *testing.T, files *os.Root, mode string) {
	t.Helper()

	trace, err := files.ReadFile("calls")
	require.NoError(t, err)

	calls := string(trace)
	assert.Contains(t, calls, "delete namespace ksail-hetzner-csi-42 ")

	wait := strings.Index(calls, "wait --for=create serviceaccount/default ")
	require.NotEqual(t, -1, wait)

	apply := strings.Index(calls, "apply --request-timeout=15s -f -")
	if mode == "waiting-for-account" {
		assert.Equal(t, -1, apply)
		require.NoFileExists(t, filepath.Join(files.Name(), "resources"))

		return
	}

	assert.Greater(t, apply, wait)
	assert.Contains(t, calls, "wait --for=jsonpath={.status.phase}=Bound pvc/ksail-csi-smoke")

	if mode != "unbound" {
		assert.Contains(t, calls, "wait --for=delete pv/pvc-test-volume")
	}

	objects, err := files.ReadFile("resources")
	require.NoError(t, err)
	assert.Contains(t, string(objects), "storageClassName: hcloud-volumes")
	assert.Contains(t, string(objects), "claimName: ksail-csi-smoke")
}

const hetznerCSIProbeHCloud = `#!/usr/bin/env bash
set -euo pipefail
printf '%s\n' "$*" >>"$HCLOUD_CALLS"
case "$*" in
  "volume list -o json -l managed-by=csi-driver,pvc-namespace=ksail-hetzner-csi-42,pvc-name=ksail-csi-smoke")
    [[ "$CLOUD_MODE" != unreadable ]] || exit 99
    if [[ "$CLOUD_MODE" == absent ]]; then
      echo '[]'
      exit
    fi
    namespace=ksail-hetzner-csi-42
    server=null
    [[ "$CLOUD_MODE" != foreign ]] || namespace=ksail-hetzner-csi-41
    [[ "$CLOUD_MODE" != attached ]] || server=55
    deleted=false
    deleted_second=false
    [[ ! -f "$HCLOUD_DELETED" || "$CLOUD_MODE" == retained ]] || deleted=true
    [[ ! -f "$HCLOUD_DELETED-second" ]] || deleted_second=true
    jq -nc --arg ns "$namespace" --arg mode "$CLOUD_MODE" --argjson server "$server" \
      --argjson deleted "$deleted" --argjson deleted_second "$deleted_second" '
      def volume($id; $pv; $namespace; $server):
        {id:$id,name:$pv,server:$server,labels:{"managed-by":"csi-driver",
          "pvc-namespace":$namespace,"pvc-name":"ksail-csi-smoke","pv-name":$pv}};
      [if $deleted then empty else volume(123; "pvc-9072a414-15af-4ebb-a7c9-140f9c112f14"; $ns; $server) end,
       if $deleted_second or ($mode | IN("multiple","mixed-foreign","mixed-attached") | not) then empty
       else volume(124; "pvc-13431f11-27af-4ebb-a7c9-140f9c112f14";
         (if $mode == "mixed-foreign" then "ksail-hetzner-csi-41" else $ns end);
         (if $mode == "mixed-attached" then 55 else null end)) end]'
    ;;
  "volume delete 123") touch "$HCLOUD_DELETED" ;;
  "volume delete 124") touch "$HCLOUD_DELETED-second" ;;
  *) exit 99 ;;
esac
`

func TestHetznerCSIFallbackReclaimsOnlyTheWorkflowsDetachedVolume(t *testing.T) {
	t.Parallel()

	const script = ".github/actions/ksail-system-test/verify-hetzner-csi-storage.sh"

	root := repositoryRootForSchematicTrial(t)

	tests := []struct {
		mode        string
		success     bool
		deletions   []string
		inventories int
	}{
		{mode: "absent", success: true, inventories: 1},
		{mode: "owned", success: true, deletions: []string{"123"}, inventories: 2},
		{mode: "unreadable", inventories: 1},
		{mode: "foreign", inventories: 1},
		{mode: "attached", inventories: 1},
		{mode: "retained", deletions: []string{"123"}, inventories: 2},
		{mode: "multiple", success: true, deletions: []string{"123", "124"}, inventories: 2},
		{mode: "mixed-foreign", inventories: 1},
		{mode: "mixed-attached", deletions: []string{"123"}, inventories: 2},
	}

	for _, testCase := range tests {
		t.Run(testCase.mode, func(t *testing.T) {
			t.Parallel()

			temp := t.TempDir()
			files, err := os.OpenRoot(temp)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, files.Close()) })
			writeExecutableStub(t, filepath.Join(temp, "hcloud"), hetznerCSIProbeHCloud)

			command := exec.CommandContext(t.Context(), "bash", script, "cleanup")
			command.Dir = root

			command.Env = append(
				os.Environ(),
				"PATH="+temp+string(os.PathListSeparator)+os.Getenv("PATH"),
				"HCLOUD_CALLS="+filepath.Join(temp, "calls"),
				"HCLOUD_DELETED="+filepath.Join(temp, "deleted"),
				"HCLOUD_TOKEN=fixture-credential",
				"CLOUD_MODE="+testCase.mode,
				"GITHUB_RUN_ID=42",
				"GITHUB_RUN_ATTEMPT=3", // The first attempt's volume remains visible to a cleanup rerun.
			)

			out, err := command.CombinedOutput()
			if testCase.success {
				require.NoError(t, err, "%s", out)
			} else {
				require.Error(t, err, "%s", out)
			}

			assertHetznerCSIReclaimCalls(t, files, testCase.deletions, testCase.inventories)
		})
	}
}

func assertHetznerCSIReclaimCalls(
	t *testing.T,
	files *os.Root,
	expectedDeletions []string,
	inventoryReads int,
) {
	t.Helper()

	trace, err := files.ReadFile("calls")
	require.NoError(t, err)

	var deletions []string

	for line := range strings.SplitSeq(string(trace), "\n") {
		if id, ok := strings.CutPrefix(line, "volume delete "); ok {
			deletions = append(deletions, id)
		}
	}

	assert.Equal(t, expectedDeletions, deletions)
	assert.Equal(t, inventoryReads, strings.Count(string(trace), "volume list "))
}
