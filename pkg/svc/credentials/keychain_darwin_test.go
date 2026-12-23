package credentials_test

import (
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/svc/credentials"
	"github.com/stretchr/testify/assert"
	"github.com/zalando/go-keyring"
)

func TestDetectStore_ATemporaryHomeHasNoKeychain(t *testing.T) {
	// Without the check, the mocked write would succeed and report a usable keychain.
	keyring.MockInit()
	t.Setenv("HOME", t.TempDir())

	store, available := credentials.DetectStore()

	assert.False(t, available)
	assert.IsType(t, &credentials.MemoryStore{}, store)
}
