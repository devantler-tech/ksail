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

const (
	watchAPIScript    = "../../.github/actions/ksail-system-test/watch-kubernetes-api.sh"
	scaleDownStepName = "🧪 ksail cluster update — control-plane scale-down"
	// steadyAPI is a watch in which every request was answered.
	steadyAPI = "............"
)

// apiLog builds a watch log with one answer per character ('.' ok, 'x' fail), one second apart.
func apiLog(answers string) string {
	var log strings.Builder

	start := 0

	for _, answer := range answers {
		result := "ok"
		if answer == 'x' {
			result = "fail"
		}

		start += 1000
		fmt.Fprintf(&log, "%d %d %s\n", start, start+500, result)
	}

	return log.String()
}

func TestAPIWatchVerdict(t *testing.T) {
	t.Parallel()

	for _, scenario := range []struct {
		name, log, reason string
	}{
		{name: "every request answered", log: apiLog(steadyAPI) + "end\n"},
		{name: "single failures apart", log: apiLog("...x....x...") + "end\n"},
		{
			name: "away for less than the limit", log: apiLog("....xxx.....") + "end\n",
		},
		{
			name: "away for longer than the limit", log: apiLog("....xxxx....") + "end\n",
			reason: "the API was away too long",
		},
		{
			name: "one slow answer", log: apiLog(steadyAPI) + "12600 19700 ok\nend\n",
			reason: "the API was away too long",
		},
		{
			name: "a failure and then a slow answer", log: apiLog(steadyAPI+"x") + "13600 17100 ok\nend\n",
			reason: "the API was away too long",
		},
		{
			name: "exactly the limit", log: apiLog(steadyAPI) + "12600 17000 ok\nend\n",
		},
		{
			name: "away at the end", log: apiLog(".........."+"xxxxxx") + "end\n",
			reason: "the API was away too long",
		},
		{
			name: "away at the start", log: apiLog("xxxxxx"+"..........") + "end\n",
			reason: "the API was away too long",
		},
		{
			name: "never answered", log: apiLog("xxxxxxxxxxxx") + "end\n",
			reason: "the API never answered",
		},
		{name: "watcher died", log: apiLog(steadyAPI), reason: "not watched to the end"},
		{name: "empty log", log: "", reason: "not watched to the end"},
		{name: "only an end", log: "end\n", reason: "only 0 requests"},
		{name: "too few requests", log: apiLog("...") + "end\n", reason: "only 3 requests"},
		{name: "unreadable line", log: apiLog(steadyAPI) + "1 2 maybe\nend\n", reason: "unreadable line"},
		{name: "times run backwards", log: apiLog(steadyAPI) + "9000 9500 ok\nend\n", reason: "run backwards"},
		{name: "goes on after the end", log: apiLog(steadyAPI) + "end\n1 2 ok\n", reason: "after its end"},
		{
			name:   "long silence",
			log:    apiLog(steadyAPI) + "60000 60500 ok\nend\n",
			reason: "the API was away too long",
		},
		{
			name:   "one request that hung",
			log:    apiLog(steadyAPI) + "13000 60000 fail\nend\n",
			reason: "the API was away too long",
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			t.Parallel()
			assertAPIWatchVerdict(t, scenario.log, scenario.reason)
		})
	}
}

// assertAPIWatchVerdict expects the log to pass, or to fail with the reason when one is given.
func assertAPIWatchVerdict(t *testing.T, log, reason string) {
	t.Helper()

	path := filepath.Join(t.TempDir(), "api.log")
	require.NoError(t, os.WriteFile(path, []byte(log), 0o600))

	//nolint:gosec // The script is this repository's, the path is this test's own.
	command := exec.CommandContext(t.Context(), "bash", watchAPIScript, "verify", path)
	output, err := command.CombinedOutput()

	assert.Contains(t, string(output), "Longest time without an answer: ")

	if reason == "" {
		require.NoError(t, err, "%s", output)

		return
	}

	require.Error(t, err, "%s", output)
	assert.Contains(t, string(output), reason)
}

// The watcher must record a failing API as failing, and finish its log when told to stop.
func TestAPIWatchRecordsAnswers(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	stub := filepath.Join(dir, "kubectl")
	down := filepath.Join(dir, "down")
	log := filepath.Join(dir, "api.log")
	stop := filepath.Join(dir, "stop")

	writeExecutableStub(t, stub, "#!/usr/bin/env bash\n"+
		"[[ \"$*\" == *'get --raw=/readyz'* && ! -e \""+down+"\" ]]\n")

	//nolint:gosec // The script is this repository's, the paths are this test's own.
	command := exec.CommandContext(
		t.Context(), "bash", watchAPIScript, "watch", "kubeconfig", log, stop,
	)

	command.Env = append(os.Environ(), "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	require.NoError(t, command.Start())

	waitForLog := func(text string) {
		require.Eventually(t, func() bool {
			contents, err := os.ReadFile(log) //nolint:gosec // The path is this test's own file.

			return err == nil && strings.Contains(string(contents), text)
		}, time.Minute, 50*time.Millisecond, "the watcher never recorded %q", text)
	}

	waitForLog(" ok\n")
	require.NoError(t, os.WriteFile(down, nil, 0o600))
	waitForLog(" fail\n")
	require.NoError(t, os.WriteFile(stop, nil, 0o600))
	require.NoError(t, command.Wait())

	contents, err := os.ReadFile(log) //nolint:gosec // The path is this test's own file.
	require.NoError(t, err)
	assert.True(t, strings.HasSuffix(string(contents), " fail\nend\n"), "%s", contents)
}

func TestScaleDownTrialWatchesTheAPI(t *testing.T) {
	t.Parallel()

	run := findHarnessStep(
		t, readCompositeAction(t, systemTestActionPath).Runs.Steps, scaleDownStepName,
	).Run

	previous := -1

	for _, line := range []string{
		`bash "$API_WATCH" watch "$WATCH_DIR/kubeconfig" "$API_LOG" "$WATCH_DIR/stop" &`,
		`$SCALE_ARGS $K8S_VERSION_FLAG \`,
		`touch "$WATCH_DIR/stop"` + "\n",
		`bash "$API_WATCH" verify "$API_LOG"`,
		`exit "$API_STATUS"`,
	} {
		position := strings.Index(run, line)
		require.Greater(t, position, previous, "missing or out of order: %s", line)
		previous = position
	}
}
