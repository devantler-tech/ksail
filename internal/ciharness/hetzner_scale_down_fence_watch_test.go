package ciharness_test

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const watchFenceScript = "../../.github/actions/ksail-system-test/watch-placement-fence.sh"

// fenceLog builds a watch log with one answer per character, one second apart: 'a' accepted,
// 'r' refused, 'g' gone, '?' unclear.
func fenceLog(answers string) string {
	var log strings.Builder

	results := map[rune]string{'a': "accepted", 'r': "refused", 'g': "gone", '?': "unclear"}
	for second, answer := range answers {
		fmt.Fprintf(&log, "%d %s\n", 1000+second, results[answer])
	}

	return log.String()
}

func TestFenceWatchVerdict(t *testing.T) {
	t.Parallel()

	const held = "aaarrrrrrrrrrrr"

	for _, scenario := range []struct {
		name, log, reason string
	}{
		{name: "held until the Node was gone", log: fenceLog(held+"gg") + "end\n"},
		{name: "a few unclear answers", log: fenceLog(held+"??rrr??g") + "end\n"},
		{
			name: "never refused", log: fenceLog("aaaaaaaaaaaaaagg") + "end\n",
			reason: "never refused a Pod",
		},
		{
			name: "refused only for a moment", log: fenceLog("aaarrrgg") + "end\n",
			reason: "refused only 3 Pods",
		},
		{
			name: "a hole in the middle", log: fenceLog(held+"arrr") + "end\n",
			reason: "a Pod was allowed on the server 1 times after the fence was up",
		},
		{
			name: "taken away too early", log: fenceLog(held+"aa") + "end\n",
			reason: "a Pod was allowed on the server 2 times after the fence was up",
		},
		{
			name: "refused before the fence", log: fenceLog("rrrrrrrrrrrr") + "end\n",
			reason: "no Pod was allowed before the fence",
		},
		{
			name: "long time without an answer", log: fenceLog(held+"???????????r") + "end\n",
			reason: "nobody knows whether the fence held for 12 seconds",
		},
		{
			name: "unclear to the end", log: fenceLog(held+strings.Repeat("?", 11)) + "end\n",
			reason: "nobody knows whether the fence held for 11 seconds",
		},
		{
			name: "unclear until the Node was gone", log: fenceLog(held+strings.Repeat("?", 11)+"gg") + "end\n",
			reason: "nobody knows whether the fence held for 12 seconds",
		},
		{
			name: "long wait after the Node was gone",
			log:  fenceLog(held+strings.Repeat("g", 30)) + "end\n",
		},
		{name: "watcher died", log: fenceLog(held), reason: "not watched to the end"},
		{name: "empty log", log: "", reason: "not watched to the end"},
		{name: "unreadable line", log: fenceLog(held) + "1 maybe\nend\n", reason: "unreadable line"},
		{name: "times run backwards", log: fenceLog(held) + "900 refused\nend\n", reason: "run backwards"},
		{
			name: "goes on after the end", log: fenceLog(held) + "end\n1 refused\n",
			reason: "after its end",
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			t.Parallel()
			assertFenceVerdict(t, scenario.log, scenario.reason)
		})
	}
}

func assertFenceVerdict(t *testing.T, log, reason string) {
	t.Helper()

	path := filepath.Join(t.TempDir(), "fence.log")
	require.NoError(t, os.WriteFile(path, []byte(log), 0o600))

	//nolint:gosec // The script is this repository's, the path is this test's own.
	command := exec.CommandContext(t.Context(), "bash", watchFenceScript, "verify", path)
	output, err := command.CombinedOutput()

	assert.Contains(t, string(output), "Placement fence: ")

	if reason == "" {
		require.NoError(t, err, "%s", output)

		return
	}

	require.Error(t, err, "%s", output)
	assert.Contains(t, string(output), reason)
}

// The watcher must tell apart a refusal by the fence, any other refusal, and a Pod that was
// allowed while the Node still existed or after it was gone.
func TestFenceWatchRecordsAnswers(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	log := filepath.Join(dir, "fence.log")
	stop := filepath.Join(dir, "stop")
	state := filepath.Join(dir, "state")

	setState := func(value string) {
		pending := state + ".new"
		require.NoError(t, os.WriteFile(pending, []byte(value), 0o600))
		require.NoError(t, os.Rename(pending, state))
	}

	setState("open")
	writeExecutableStub(t, filepath.Join(dir, "kubectl"), `#!/usr/bin/env bash
state=$(<"`+state+`")
if [[ "$*" == *' get node target '* ]]; then
	[[ "$state" == gone ]] || echo node/target
	exit 0
fi
[[ "$*" == *'--dry-run=server'* && "$*" == *'"nodeName":"target"'* ]] || exit 64
case "$state" in
fenced)
	echo "ValidatingAdmissionPolicy 'ksail-control-plane-removal-abc' denied request" >&2
	exit 1
	;;
other)
	echo "ValidatingAdmissionPolicy 'something-else' denied request" >&2
	exit 1
	;;
esac
`)

	//nolint:gosec // The script is this repository's, the paths are this test's own.
	command := exec.CommandContext(
		t.Context(), "bash", watchFenceScript, "watch", "kubeconfig", "target", log, stop,
	)

	command.Env = append(os.Environ(), "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	require.NoError(t, command.Start())

	for _, step := range []struct{ state, answer string }{
		{state: "open", answer: "accepted"},
		{state: "other", answer: "unclear"},
		{state: "fenced", answer: "refused"},
		{state: "gone", answer: "gone"},
	} {
		setState(step.state)
		require.Eventually(t, func() bool {
			contents, err := os.ReadFile(log) //nolint:gosec // The path is this test's own file.

			return err == nil && strings.HasSuffix(string(contents), " "+step.answer+"\n")
		}, time.Minute, 50*time.Millisecond, "the watcher never recorded %q", step.answer)
	}

	require.NoError(t, os.WriteFile(stop, nil, 0o600))
	require.NoError(t, command.Wait())

	contents, err := os.ReadFile(log) //nolint:gosec // The path is this test's own file.
	require.NoError(t, err)
	assert.True(t, strings.HasSuffix(string(contents), "\nend\n"), "%s", contents)
}

func TestScaleDownTrialWatchesTheFence(t *testing.T) {
	t.Parallel()

	run := findHarnessStep(
		t, readCompositeAction(t, systemTestActionPath).Runs.Steps, scaleDownStepName,
	).Run

	previous := -1

	for _, line := range []string{
		`bash "$FENCE_WATCH" watch "$WATCH_DIR/kubeconfig" "$TARGET_NAME" "$FENCE_LOG" "$WATCH_DIR/stop" &`,
		`if ! grep -q ' accepted$' "$FENCE_LOG"; then`,
		`$SCALE_ARGS $K8S_VERSION_FLAG \`,
		`touch "$WATCH_DIR/stop"` + "\n",
		`wait "$FENCE_PID" || true` + "\n",
		`bash "$FENCE_WATCH" verify "$FENCE_LOG"`,
		`exit "$FENCE_STATUS"`,
		`--selector ksail.devantler.tech/control-plane-removal -o name`,
	} {
		position := strings.Index(run, line)
		require.Greater(t, position, previous, "missing or out of order: %s", line)
		previous = position
	}
}
