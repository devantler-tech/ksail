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

	cleanup := workflow.Jobs["cleanup"]

	const fallback = "🧹 Reclaim the disposable Hetzner CSI volume"

	reclaim := findHarnessStep(t, cleanup.Steps, fallback)
	assert.Contains(t, reclaim.If, "always()")
	assert.Contains(t, reclaim.If, "inputs.verify_csi_storage")
	assert.Contains(t, reclaim.Run, "verify-hetzner-csi-storage.sh cleanup")
	assert.Equal(t, "${{ secrets.HCLOUD_TOKEN }}", reclaim.Env["HCLOUD_TOKEN"])
	assert.Less(t, harnessStepIndex(t, cleanup.Steps, "🧹 Cleanup Hetzner resources (dispatch)"),
		harnessStepIndex(t, cleanup.Steps, fallback))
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

const hetznerCSIProbeHCloud = `#!/usr/bin/env bash
set -euo pipefail
printf '%s\n' "$*" >>"$HCLOUD_CALLS"
case "$*" in
  "volume list -o json -l managed-by=csi-driver,pvc-namespace=ksail-hetzner-csi-42-3,pvc-name=ksail-csi-smoke")
    [[ "$CLOUD_MODE" != unreadable ]] || exit 99
    if [[ "$CLOUD_MODE" == absent || -f "$HCLOUD_DELETED" && "$CLOUD_MODE" != retained ]]; then
      echo '[]'
      exit
    fi
    namespace=ksail-hetzner-csi-42-3
    server=null
    [[ "$CLOUD_MODE" != foreign ]] || namespace=ksail-hetzner-csi-42-2
    [[ "$CLOUD_MODE" != attached ]] || server=55
    pv=pvc-9072a414-15af-4ebb-a7c9-140f9c112f14
    jq -nc --arg ns "$namespace" --arg pv "$pv" --argjson server "$server" '[
      {id:123,name:$pv,server:$server,labels:{"managed-by":"csi-driver",
        "pvc-namespace":$ns,"pvc-name":"ksail-csi-smoke","pv-name":$pv}}
    ]'
    ;;
  "volume delete 123") touch "$HCLOUD_DELETED" ;;
  *) exit 99 ;;
esac
`

func TestHetznerCSIFallbackReclaimsOnlyTheWorkflowsDetachedVolume(t *testing.T) {
	t.Parallel()

	const script = ".github/actions/ksail-system-test/verify-hetzner-csi-storage.sh"

	root := repositoryRootForSchematicTrial(t)

	for _, mode := range []string{"absent", "owned", "unreadable", "foreign", "attached", "retained"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()

			temp := t.TempDir()
			files, err := os.OpenRoot(temp)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, files.Close()) })
			writeExecutableStub(t, filepath.Join(temp, "hcloud"), hetznerCSIProbeHCloud)

			command := exec.CommandContext(t.Context(), "bash", script, "cleanup")
			command.Dir = root

			command.Env = append(os.Environ(),
				"PATH="+temp+string(os.PathListSeparator)+os.Getenv("PATH"),
				"HCLOUD_CALLS="+filepath.Join(temp, "calls"),
				"HCLOUD_DELETED="+filepath.Join(temp, "deleted"),
				"HCLOUD_TOKEN=fixture-credential",
				"CLOUD_MODE="+mode,
				"GITHUB_RUN_ID=42",
				"GITHUB_RUN_ATTEMPT=3",
			)

			out, err := command.CombinedOutput()
			if mode == "owned" || mode == "absent" {
				require.NoError(t, err, "%s", out)
			} else {
				require.Error(t, err, "%s", out)
			}

			trace, err := files.ReadFile("calls")
			require.NoError(t, err)

			if mode == "owned" || mode == "retained" {
				assert.Contains(t, string(trace), "volume delete 123")
				assert.Equal(t, 2, strings.Count(string(trace), "volume list "))
			} else {
				assert.NotContains(t, string(trace), "volume delete ")
			}
		})
	}
}
