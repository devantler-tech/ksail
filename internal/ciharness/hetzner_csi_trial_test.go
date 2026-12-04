package ciharness_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHetznerCSIProbeRunsBeforeCleanup(t *testing.T) {
	t.Parallel()

	const (
		flag  = "HETZNER_CSI_STORAGE_TEST"
		check = "🧪 Verify Hetzner CSI storage"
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
}

const hetznerCSIProbeKubectl = `#!/usr/bin/env bash
set -euo pipefail
printf '%s\n' "$*" >>"$KUBE_CALLS"
case "$*" in
  *"rollout status deployment/hcloud-csi-controller "*) ;;
  *"get deployment/hcloud-csi-controller "*) printf '2/2' ;;
  *"get storageclass hcloud-volumes "*) printf 'csi.hetzner.cloud/Delete' ;;
  "create namespace ksail-hetzner-csi-42-1 "*) ;;
  *"apply --request-timeout=15s -f -"*) cat >"$KUBE_MANIFEST" ;;
  *"wait --for=jsonpath={.status.phase}=Bound pvc/ksail-csi-smoke "*) [[ "$KUBE_MODE" != unbound ]] ;;
  *"get pvc/ksail-csi-smoke "*) printf 'pvc-test-volume' ;;
  "delete namespace ksail-hetzner-csi-42-1 "*) ;;
  "wait --for=delete pv/pvc-test-volume "*) [[ "$KUBE_MODE" != leaked ]] ;;
  *) exit 99 ;;
esac
`

func TestHetznerCSIProbeRequiresBindingAndDeletesItsNamespace(t *testing.T) {
	t.Parallel()

	const script = ".github/actions/ksail-system-test/verify-hetzner-csi-storage.sh"

	root := repositoryRootForSchematicTrial(t)

	for _, mode := range []string{"bound", "unbound", "leaked"} {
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

			trace, err := files.ReadFile("calls")
			require.NoError(t, err)
			assert.Contains(
				t,
				string(trace),
				"wait --for=jsonpath={.status.phase}=Bound pvc/ksail-csi-smoke",
			)
			assert.Contains(t, string(trace), "delete namespace ksail-hetzner-csi-42-1")

			if mode != "unbound" {
				assert.Contains(t, string(trace), "wait --for=delete pv/pvc-test-volume")
			}

			objects, err := files.ReadFile("resources")
			require.NoError(t, err)
			assert.Contains(t, string(objects), "storageClassName: hcloud-volumes")
			assert.Contains(t, string(objects), "claimName: ksail-csi-smoke")
		})
	}
}
