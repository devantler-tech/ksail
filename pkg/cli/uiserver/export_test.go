package uiserver

import (
	"context"
	"time"

	"github.com/devantler-tech/ksail/v7/pkg/svc/credentials"
	"github.com/devantler-tech/ksail/v7/pkg/webui/api"
)

// UpdateAppSettingsForTest exposes the Settings adapter's app-settings path so the package's
// external test can assert how domain validation errors map onto the API's client-error type,
// without standing up an HTTP server.
func UpdateAppSettingsForTest(
	ctx context.Context,
	manager *credentials.Manager,
	request api.AppSettings,
) (api.AppSettings, error) {
	return settingsService{manager: manager}.UpdateAppSettings(ctx, request)
}

// UpdateCredentialsForTest saves credentials while the system's credential store is unavailable.
func UpdateCredentialsForTest(
	ctx context.Context,
	manager *credentials.Manager,
	request api.SettingsUpdateRequest,
) (api.SettingsResponse, error) {
	store := credentials.NewWaitingStore()
	store.Answer(credentials.NewMemoryStore(), false)

	return settingsService{manager: manager, store: store}.Update(ctx, request)
}

// SettingsForTest returns the manager and the Settings service of a server whose credential store answers through
// detect. It waits for that answer no longer than limit.
func SettingsForTest(
	detect func() (credentials.Store, bool),
	limit time.Duration,
) (*credentials.Manager, api.SettingsService) {
	manager, store := newCredentialManager(detect, limit)

	return manager, settingsService{manager: manager, store: store}
}
