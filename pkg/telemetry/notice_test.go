package telemetry_test

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/telemetry"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTheNoticeComesOnceAndTurnsNothingOn(t *testing.T) {
	t.Parallel()

	target := newServer(t, nil)
	client := newClient(t, target, "", nil)

	var first, second bytes.Buffer

	runWithTerminal(client, nil, &first, "cluster", "create")
	runWithTerminal(client, nil, &second, "cluster", "create")

	assert.Contains(t, first.String(), "Devantler Tech")
	assert.Contains(t, first.String(), "ksail telemetry on\n")
	assert.Empty(t, second.String())
	assert.Equal(t, telemetry.Status{Reason: "you have not turned it on"}, client.Status())
	assert.Zero(t, target.requests.Load())

	assert.NoFileExists(t, client.SettingPath, "the notice must not write to the setting")

	require.NoError(t, client.Set(true))
	assert.True(t, client.Status().Enabled)
}

func TestTheNoticeStaysAwayFromTheWrongPlaces(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		setting   string
		env       map[string]string
		result    error
		args      []string
		version   string
		noAddress bool
	}{
		"CI":                          {env: map[string]string{"CI": "true"}},
		"DO_NOT_TRACK":                {env: map[string]string{"DO_NOT_TRACK": "1"}},
		"started by an assistant":     {env: map[string]string{"KSAIL_STARTED_BY": "mcp"}},
		"already turned on":           {setting: "on\n"},
		"already turned off":          {setting: "off\n"},
		"unreadable choice":           {setting: "???"},
		"the command failed":          {result: errPrivate},
		"help":                        {args: []string{"cluster", "create", "--help"}},
		"a command group":             {args: []string{"cluster"}},
		"the telemetry command":       {args: []string{"telemetry", "off"}},
		"a development build":         {version: "dev"},
		"a build that has no address": {noAddress: true},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			client := newClient(t, newServer(t, nil), test.setting, test.env)
			if test.version != "" {
				client.Version = test.version
			}

			if test.noAddress {
				client.Endpoint = ""
			}

			args := test.args
			if args == nil {
				args = []string{"cluster", "create"}
			}

			before := client.Status()

			var seen bytes.Buffer

			runWithTerminal(client, test.result, &seen, args...)

			assert.Empty(t, seen.String())
			assert.Equal(t, before, client.Status())
		})
	}
}

func TestANoticeThatCannotBeRememberedIsNotShown(t *testing.T) {
	t.Parallel()

	client := newClient(t, newServer(t, nil), "", nil)
	blocker := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(blocker, nil, 0o600))

	client.SettingPath = filepath.Join(blocker, "telemetry")

	var seen bytes.Buffer

	runWithTerminal(client, nil, &seen, "cluster", "create")

	assert.Empty(t, seen.String())
}

func TestThereIsNoNoticeWithoutAPlaceForTheSetting(t *testing.T) {
	t.Parallel()

	client := newClient(t, newServer(t, nil), "", nil)
	client.SettingPath = ""

	var seen bytes.Buffer

	runWithTerminal(client, nil, &seen, "cluster", "create")

	assert.Empty(t, seen.String())
}
