package uiserver_test

import (
	"context"
	"os"
	"testing"
	"time"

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

// A credential store that does not answer, such as a macOS Keychain that waits for the user, must not hold the
// start, because the desktop app opens its first window after it. Overlay changes the environment, so the test
// does not run in parallel.
func TestStartDoesNotWaitForACredentialStoreThatDoesNotAnswer(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	key := credentials.HetznerToken
	envVar := credentials.DefaultEnvVar(key)
	t.Setenv(envVar, "from the environment")

	system := credentials.NewMemoryStore()
	require.NoError(t, system.Set(key, "from the store"))

	unlock := make(chan struct{})
	manager, settings := uiserver.SettingsForTest(func() (credentials.Store, bool) {
		<-unlock

		return system, true
	}, time.Millisecond)

	response, err := settings.Get(t.Context())
	require.NoError(t, err)
	require.True(t, response.SecureStoragePending)
	require.False(t, response.SecureStorageAvailable)
	require.Equal(t, "from the environment", manager.Value(key))

	request := api.SettingsUpdateRequest{
		Updates: []api.CredentialUpdate{{Key: string(key), Value: new("new")}},
	}
	_, err = settings.Update(t.Context(), request)
	require.ErrorIs(t, err, api.ErrInvalid, "nothing is saved where it would later disappear from")

	close(unlock)

	// The stored value reaches the environment of the process, where providers read it, last.
	require.Eventually(t, func() bool { return os.Getenv(envVar) == "from the store" },
		10*time.Second, time.Millisecond)

	response, err = settings.Update(t.Context(), request)
	require.NoError(t, err)
	require.False(t, response.SecureStoragePending)
	require.True(t, response.SecureStorageAvailable)

	stored, _, err := system.Get(key)
	require.NoError(t, err)
	require.Equal(t, "new", stored)
}

// The usual start waits for a store that answers, so stored credentials are there from the first request.
func TestStartUsesACredentialStoreThatAnswers(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	key := credentials.HetznerToken
	t.Setenv(credentials.DefaultEnvVar(key), "")

	system := credentials.NewMemoryStore()
	require.NoError(t, system.Set(key, "from the store"))

	manager, settings := uiserver.SettingsForTest(func() (credentials.Store, bool) {
		return system, true
	}, time.Minute)

	require.Equal(t, "from the store", os.Getenv(credentials.DefaultEnvVar(key)))
	require.Equal(t, "from the store", manager.ExplicitValue(key))

	response, err := settings.Get(t.Context())
	require.NoError(t, err)
	require.False(t, response.SecureStoragePending)
	require.True(t, response.SecureStorageAvailable)
}
