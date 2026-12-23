package hetzner

import "context"

// EnsureSecretForTest exposes ensureSecret for testing.
var EnsureSecretForTest = ensureSecret //nolint:gochecknoglobals // Standard Go export_test.go pattern.

// NetworkSecretDataForTest exposes networkSecretData for testing.
func (h *Installer) NetworkSecretDataForTest(ctx context.Context) map[string][]byte {
	return h.networkSecretData(ctx)
}
