package telemetry_test

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/devantler-tech/ksail/v7/pkg/telemetry"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const asked = "May KSail send these counts?"

// person is a terminal where the user types text. The returned buffer holds what they see.
func person(text string) (telemetry.Terminal, *bytes.Buffer) {
	var seen bytes.Buffer

	return telemetry.Terminal{Interactive: true, In: strings.NewReader(text), Out: &seen}, &seen
}

func TestOnlyATypedYesTurnsTelemetryOn(t *testing.T) {
	t.Parallel()

	for answer, enabled := range map[string]bool{
		"yes\n": true, " YES \n": true,
		"no\n": false, "y\n": false, "\n": false, "": false, "yes please\n": false, "kubectl get pods\n": false,
	} {
		t.Run(answer, func(t *testing.T) {
			t.Parallel()

			target := newServer(t, nil)
			client := newClient(t, target, "", nil)

			terminal, seen := person(answer)
			runAndAsk(client, nil, terminal, "cluster", "create")

			assert.Contains(t, seen.String(), asked)
			assert.Contains(t, seen.String(), "Devantler Tech")
			assert.Equal(t, enabled, client.Status().Enabled)
			assert.Zero(t, target.requests.Load(), "the command before the answer is never counted")

			// The question never comes back, whatever the answer was.
			terminal, seen = person("yes\n")
			runAndAsk(client, nil, terminal, "cluster", "create")

			assert.Empty(t, seen.String())
			assert.Equal(t, enabled, client.Status().Enabled)
		})
	}
}

func TestNobodyIsAskedInTheWrongPlace(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		setting  string
		env      map[string]string
		result   error
		args     []string
		version  string
		endpoint string
		piped    bool
	}{
		"not a terminal":              {piped: true},
		"CI":                          {env: map[string]string{"CI": "true"}},
		"DO_NOT_TRACK":                {env: map[string]string{"DO_NOT_TRACK": "1"}},
		"started by an assistant":     {env: map[string]string{"KSAIL_STARTED_BY": "mcp"}},
		"already said yes":            {setting: "on\n"},
		"already said no":             {setting: "off\n"},
		"unreadable choice":           {setting: "???"},
		"the command failed":          {result: errPrivate},
		"help":                        {args: []string{"cluster", "create", "--help"}},
		"a command group":             {args: []string{"cluster"}},
		"the telemetry command":       {args: []string{"telemetry", "off"}},
		"a development build":         {version: "dev"},
		"a build that has no address": {endpoint: "none"},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			client := newClient(t, newServer(t, nil), test.setting, test.env)
			if test.version != "" {
				client.Version = test.version
			}

			if test.endpoint != "" {
				client.Endpoint = ""
			}

			args := test.args
			if args == nil {
				args = []string{"cluster", "create"}
			}

			terminal, seen := person("yes\n")
			terminal.Interactive = !test.piped
			before := client.Status()

			runAndAsk(client, test.result, terminal, args...)

			assert.Empty(t, seen.String())
			assert.Equal(t, before, client.Status())
		})
	}
}

func TestAQuestionThatCannotBeRememberedIsNotAsked(t *testing.T) {
	t.Parallel()

	client := newClient(t, newServer(t, nil), "", nil)
	blocker := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(blocker, nil, 0o600))

	client.SettingPath = filepath.Join(blocker, "telemetry")

	terminal, seen := person("yes\n")
	runAndAsk(client, nil, terminal, "cluster", "create")

	assert.Empty(t, seen.String())
}

func TestSilenceEndsTheQuestionAndMeansNo(t *testing.T) {
	t.Parallel()

	client := newClient(t, newServer(t, nil), "", nil)

	silent, keyboard := io.Pipe()

	t.Cleanup(func() { _ = keyboard.Close() })

	terminal, seen := person("")
	terminal.In = silent
	terminal.Timeout = 10 * time.Millisecond

	runAndAsk(client, nil, terminal, "cluster", "create")

	assert.Contains(t, seen.String(), "will not ask again")
	assert.False(t, client.Status().Enabled)
}

func TestTheQuestionIsRememberedBeforeTheAnswer(t *testing.T) {
	t.Parallel()

	client := newClient(t, newServer(t, nil), "", nil)
	terminal, _ := person("")
	terminal.In = readerFunc(func([]byte) (int, error) {
		content, err := os.ReadFile(client.SettingPath)
		if err != nil {
			return 0, io.ErrUnexpectedEOF
		}

		assert.Equal(t, "asked\n", string(content))
		assert.Equal(t, telemetry.Status{Reason: "you have not turned it on"}, client.Status())

		return 0, io.EOF
	})

	runAndAsk(client, nil, terminal, "cluster", "create")
}

type readerFunc func(buffer []byte) (int, error)

func (read readerFunc) Read(buffer []byte) (int, error) { return read(buffer) }
