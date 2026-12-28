package credentials_test

import (
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/devantler-tech/ksail/v7/pkg/svc/credentials"
	"github.com/stretchr/testify/require"
)

// slowStore holds up the first read of one credential until it is told to go on.
type slowStore struct {
	*credentials.MemoryStore

	slowKey credentials.Key
	held    atomic.Bool
	reached chan struct{}
	goOn    chan struct{}
}

func (s *slowStore) Get(key credentials.Key) (string, bool, error) {
	if key == s.slowKey && s.held.CompareAndSwap(false, true) {
		close(s.reached)
		<-s.goOn
	}

	//nolint:wrapcheck // The test needs the store's own answer.
	return s.MemoryStore.Get(key)
}

// A save while the first overlay still reads from a slow store must win over the older values that it read.
// The manager changes the environment, so the test does not run in parallel.
func TestOverlayNeverUndoesALaterSave(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	key, keys := credentials.HetznerToken, credentials.AllKeys()
	envVar := credentials.DefaultEnvVar(key)
	t.Setenv(envVar, "")

	store := &slowStore{
		MemoryStore: credentials.NewMemoryStore(),
		slowKey:     keys[len(keys)-1],
		reached:     make(chan struct{}),
		goOn:        make(chan struct{}),
	}
	require.NotEqual(t, key, store.slowKey)
	require.NoError(t, store.Set(key, "old"))

	manager, err := credentials.NewManager(store)
	require.NoError(t, err)

	overlaid, saved := make(chan error, 1), make(chan error, 1)

	go func() { overlaid <- manager.Overlay() }()

	<-store.reached

	go func() {
		saved <- manager.Update([]credentials.CredentialUpdate{{Key: key, Value: new("new")}})
	}()

	// The new value is stored before the save applies it, so from here on only the order of the two counts.
	require.Eventually(t, func() bool {
		value, _, _ := store.MemoryStore.Get(key)

		return value == "new"
	}, 10*time.Second, time.Millisecond)
	// Without the wait for each other, the save would finish now, before the first overlay goes on.
	var saveErr error

	early := false

	select {
	case saveErr = <-saved:
		early = true
	case <-time.After(100 * time.Millisecond):
	}

	close(store.goOn)
	require.NoError(t, <-overlaid)

	if !early {
		saveErr = <-saved
	}

	require.NoError(t, saveErr)
	require.Equal(t, "new", os.Getenv(envVar))
}
