package uiserver_test

import (
	"context"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/cli/uiserver"
	"github.com/devantler-tech/ksail/v7/pkg/svc/credentials"
	"github.com/devantler-tech/ksail/v7/pkg/webui/api"
	"github.com/stretchr/testify/require"
)

// Every chat field the Settings page can submit is client input, so rejecting one has to answer 4xx
// rather than 5xx. The adapter maps that by wrapping api.ErrInvalid, and a field missing from that
// mapping is indistinguishable to the caller from the server failing to save.
func TestUpdateAppSettingsMapsChatValidationErrorsToInvalid(t *testing.T) {
	t.Parallel()

	for name, request := range map[string]api.AppSettings{
		"provider":         {Chat: api.ChatSettings{Provider: "unknown"}},
		"wire API":         {Chat: api.ChatSettings{WireAPI: "messages"}},
		"reasoning effort": {Chat: api.ChatSettings{ReasoningEffort: "extreme"}},
		"API key env var":  {Chat: api.ChatSettings{APIKeyEnvVar: "TEAM=KEY"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			manager, err := credentials.NewManager(credentials.NewMemoryStore())
			require.NoError(t, err)

			_, err = uiserver.UpdateAppSettingsForTest(context.Background(), manager, request)

			require.ErrorIs(t, err, api.ErrInvalid)
		})
	}
}

// A change that a restart would undo must not be reported as saved. The manager writes a settings file and
// sets environment variables, so the test uses its own home folder and does not run in parallel.
func TestUpdateRefusesChangesThatWouldNotLastWithoutTheCredentialStore(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("TEST_HCLOUD", "")

	key := credentials.HetznerToken
	t.Setenv(credentials.DefaultEnvVar(key), "")

	manager, err := credentials.NewManager(credentials.NewMemoryStore())
	require.NoError(t, err)

	update := func(envVar, value *string) error {
		_, err := uiserver.UpdateCredentialsForTest(
			t.Context(), manager, api.SettingsUpdateRequest{
				Updates: []api.CredentialUpdate{{Key: string(key), EnvVar: envVar, Value: value}},
			},
		)

		return err //nolint:wrapcheck // the test checks the error itself
	}

	require.ErrorIs(t, update(nil, new("")), api.ErrInvalid, "nothing here to clear")
	refused := update(new("TEST_HCLOUD"), new("new"))
	require.ErrorIs(t, refused, api.ErrInvalid, "a new name and value")
	require.ErrorContains(t, refused, "this session only", "the value will not last")
	require.Equal(t, credentials.DefaultEnvVar(key), manager.EnvVar(key), "the name is not saved")

	require.NoError(t, update(new(credentials.DefaultEnvVar(key)), new("new")), "the same name")
	require.Equal(t, "new", manager.ExplicitValue(key))
	require.NoError(t, update(nil, new("")), "a value of this session can be cleared")
	require.NoError(t, update(new("TEST_HCLOUD"), nil), "a name alone lasts")
}
