package uiserver

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/svc/credentials"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provider/hetzner"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provider/omni"
	"github.com/devantler-tech/ksail/v7/pkg/webui/api"
)

// storeAnswerLimit is how long the start waits for the system's credential store. A working store answers well
// within it. One that asks the user first, such as a locked macOS Keychain, answers later or never.
const storeAnswerLimit = 3 * time.Second

// newCredentialManager builds the credential manager backing the local UI's resolution, env overlay,
// and Settings page. It degrades gracefully: a corrupt settings file yields nil (the caller then
// falls back to plain environment resolution with no Settings page).
//
// It returns after limit even when the system's credential store has not answered, because the desktop app opens
// its first window only after this. Credentials then come from the environment until detect returns, and the
// Settings page says so. The returned store reports whether it still waits and whether values persist.
func newCredentialManager(
	detect func() (credentials.Store, bool),
	limit time.Duration,
) (*credentials.Manager, *credentials.WaitingStore) {
	store := credentials.NewWaitingStore()

	manager, err := credentials.NewManager(store)
	if err != nil {
		slog.Warn("credential settings unavailable", "error", err)

		return nil, store
	}

	// The settings that need no store, such as the editor, apply whatever the store does.
	overlayCredentials(manager)

	ready := make(chan struct{})

	go func() {
		defer close(ready)

		answer, persistent := detect()
		if !persistent {
			slog.Warn("OS secure store unavailable; credential overrides will not persist " +
				"(set provider credentials via environment variables instead)")
		}

		store.Answer(answer, persistent)
		overlayCredentials(manager)
	}()

	select {
	case <-ready:
	case <-time.After(limit):
		slog.Warn("OS secure store has not answered yet; stored credentials are used once it does")
	}

	return manager, store
}

func overlayCredentials(manager *credentials.Manager) {
	err := manager.Overlay()
	if err != nil {
		slog.Warn("failed to apply stored credentials to the environment", "error", err)
	}
}

// settingsService adapts a credentials.Manager to the operator API's SettingsService, mapping the
// domain status/update types onto the wire types and translating validation errors to client errors.
type settingsService struct {
	manager *credentials.Manager
	// store is the one the manager uses. It tells the SPA whether secrets are securely persisted, so that the
	// page never claims it when credentials fall back to an in-memory store or the system has not answered.
	store *credentials.WaitingStore
}

func (s settingsService) Get(_ context.Context) (api.SettingsResponse, error) {
	statuses, err := s.manager.Status()
	if err != nil {
		return api.SettingsResponse{}, fmt.Errorf("read credential settings: %w", err)
	}

	return api.SettingsResponse{
		Credentials:            toCredentialSettings(statuses),
		SecureStorageAvailable: s.store.Persistent(),
		SecureStoragePending:   s.store.Waiting(),
	}, nil
}

func (s settingsService) Update(
	ctx context.Context,
	request api.SettingsUpdateRequest,
) (api.SettingsResponse, error) {
	if s.store.Waiting() {
		return api.SettingsResponse{}, fmt.Errorf(
			"%w: %w; answer its question if it shows one, and then save again",
			api.ErrInvalid, credentials.ErrStoreWaiting,
		)
	}

	updates := make([]credentials.CredentialUpdate, 0, len(request.Updates))
	for _, update := range request.Updates {
		updates = append(updates, credentials.CredentialUpdate{
			Key:    credentials.Key(update.Key),
			EnvVar: update.EnvVar,
			Value:  update.Value,
		})
	}

	if !s.store.Persistent() {
		err := refuseUnkeptChanges(s.manager, updates)
		if err != nil {
			return api.SettingsResponse{}, err
		}
	}

	err := s.manager.Update(updates)
	if errors.Is(err, credentials.ErrInvalidEnvVarName) ||
		errors.Is(err, credentials.ErrUnknownCredential) {
		return api.SettingsResponse{}, fmt.Errorf("%w: %w", api.ErrInvalid, err)
	}

	if err != nil {
		return api.SettingsResponse{}, fmt.Errorf("update credential settings: %w", err)
	}

	return s.Get(ctx)
}

// refuseUnkeptChanges stops single changes that seem to last, but that a restart would undo. Without the system's
// store, KSail cannot see or change a credential that was saved there earlier.
func refuseUnkeptChanges(
	manager *credentials.Manager,
	updates []credentials.CredentialUpdate,
) error {
	renamed := map[credentials.Key]bool{}

	for _, update := range updates {
		if update.EnvVar != nil {
			name := cmp.Or(*update.EnvVar, credentials.DefaultEnvVar(update.Key))
			renamed[update.Key] = renamed[update.Key] || name != manager.EnvVar(update.Key)
		}
	}

	for _, update := range updates {
		if update.Value == nil {
			continue
		}

		// The name would last and the value would not, so an old value could return under the new name.
		if renamed[update.Key] {
			return fmt.Errorf(
				"%w: the system's credential store is unavailable, so save the new name of %q first, "+
					"and then its value, which lasts for this session only",
				api.ErrInvalid,
				update.Key,
			)
		}

		if *update.Value == "" && manager.ExplicitValue(update.Key) == "" {
			return fmt.Errorf(
				"%w: the system's credential store is unavailable, so %q cannot be removed from it",
				api.ErrInvalid, update.Key,
			)
		}
	}

	return nil
}

func (s settingsService) AppSettings(_ context.Context) (api.AppSettings, error) {
	return toAPIAppSettings(s.manager.AppSettings()), nil
}

func (s settingsService) UpdateAppSettings(
	ctx context.Context,
	request api.AppSettings,
) (api.AppSettings, error) {
	err := s.manager.UpdateAppSettings(credentials.AppSettings{
		Editor:              request.Editor,
		AWSSSORenewal:       request.AWSSSORenewal,
		ChatProvider:        v1alpha1.AIProvider(request.Chat.Provider),
		ChatModel:           request.Chat.Model,
		ChatReasoningEffort: request.Chat.ReasoningEffort,
		ChatBaseURL:         request.Chat.BaseURL,
		ChatAPIKeyEnvVar:    request.Chat.APIKeyEnvVar,
		ChatWireAPI:         request.Chat.WireAPI,
		ChatAzureAPIVersion: request.Chat.AzureAPIVersion,
	})
	if errors.Is(err, credentials.ErrInvalidReasoningEffort) ||
		errors.Is(err, credentials.ErrInvalidAIProvider) ||
		errors.Is(err, credentials.ErrInvalidAIWireAPI) ||
		errors.Is(err, credentials.ErrInvalidEnvVarName) {
		return api.AppSettings{}, fmt.Errorf("%w: %w", api.ErrInvalid, err)
	}

	if err != nil {
		return api.AppSettings{}, fmt.Errorf("update app settings: %w", err)
	}

	return s.AppSettings(ctx)
}

// TestConnection validates the stored credentials for a provider by making one cheap authenticated
// API call. Credentials resolve from the environment (the Manager overlays stored secrets there), so
// the zero options use the default variable names. A failed connection is reported via the result;
// an unsupported provider returns an ErrInvalid error so the handler answers 400.
func (s settingsService) TestConnection(
	ctx context.Context,
	provider string,
) (api.CredentialTestResult, error) {
	var err error

	switch strings.ToLower(provider) {
	case "hetzner":
		err = hetzner.ValidateCredentials(ctx, v1alpha1.OptionsHetzner{})
	case "omni":
		err = omni.ValidateCredentials(ctx, v1alpha1.OptionsOmni{})
	default:
		return api.CredentialTestResult{}, fmt.Errorf(
			"%w: connection testing is not supported for provider %q",
			api.ErrInvalid,
			provider,
		)
	}

	result := api.CredentialTestResult{
		Provider: provider,
		OK:       err == nil,
		Message:  "Connection successful.",
	}
	if err != nil {
		result.Message = err.Error()
	}

	return result, nil
}

func toAPIAppSettings(app credentials.AppSettings) api.AppSettings {
	return api.AppSettings{
		Editor:        app.Editor,
		AWSSSORenewal: app.AWSSSORenewal,
		Chat: api.ChatSettings{
			Provider:        string(app.ChatProvider),
			Model:           app.ChatModel,
			ReasoningEffort: app.ChatReasoningEffort,
			BaseURL:         app.ChatBaseURL,
			APIKeyEnvVar:    app.ChatAPIKeyEnvVar,
			WireAPI:         app.ChatWireAPI,
			AzureAPIVersion: app.ChatAzureAPIVersion,
		},
	}
}

func toCredentialSettings(statuses []credentials.CredentialStatus) []api.CredentialSetting {
	settings := make([]api.CredentialSetting, 0, len(statuses))
	for _, status := range statuses {
		settings = append(settings, api.CredentialSetting{
			Key:      string(status.Key),
			Provider: credentials.ProviderFor(status.Key),
			Label:    credentials.Label(status.Key),
			EnvVar:   status.EnvVar,
			Secret:   status.Secret,
			Stored:   status.Stored,
			Source:   status.Source,
			Value:    status.Value,
		})
	}

	return settings
}
