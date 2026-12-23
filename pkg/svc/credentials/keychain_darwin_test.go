package credentials_test

import (
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/svc/credentials"
	"github.com/stretchr/testify/assert"
)

func TestDetectStore_ATemporaryHomeHasNoKeychain(t *testing.T) {
	seedProbe(t)
	t.Setenv("HOME", t.TempDir())

	store, available := credentials.DetectStore()

	assert.False(t, available)
	assert.IsType(t, &credentials.MemoryStore{}, store)
	assertProbeUntouched(t)
}
