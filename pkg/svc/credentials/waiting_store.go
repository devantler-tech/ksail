package credentials

import (
	"errors"
	"sync"
)

// ErrStoreWaiting indicates that the system's credential store has not answered yet, so nothing can be saved.
var ErrStoreWaiting = errors.New("the system's credential store has not answered yet")

// WaitingStore stands in for a store that may answer late, such as a macOS Keychain that is locked or asks the
// user a question first. Until Answer is called it holds nothing and refuses changes, so that nothing is saved
// in a place it would later disappear from. After that, every call goes to the store that answered.
type WaitingStore struct {
	mu         sync.RWMutex
	store      Store
	persistent bool
}

// NewWaitingStore returns a store that waits for Answer.
func NewWaitingStore() *WaitingStore {
	return &WaitingStore{}
}

// Answer ends the wait. It takes what DetectStore returns.
func (w *WaitingStore) Answer(store Store, persistent bool) {
	w.mu.Lock()
	defer w.mu.Unlock()

	w.store, w.persistent = store, persistent
}

// Waiting reports whether the store has still not answered.
func (w *WaitingStore) Waiting() bool {
	return w.answered() == nil
}

// Persistent reports whether values outlast this process. It is false while waiting.
func (w *WaitingStore) Persistent() bool {
	w.mu.RLock()
	defer w.mu.RUnlock()

	return w.persistent
}

// Get implements Store. While waiting, no value is present, so credentials come from the environment.
func (w *WaitingStore) Get(key Key) (string, bool, error) {
	store := w.answered()
	if store == nil {
		return "", false, nil
	}

	return store.Get(key) //nolint:wrapcheck // the store that answered already names the failure
}

// Set implements Store.
func (w *WaitingStore) Set(key Key, value string) error {
	store := w.answered()
	if store == nil {
		return ErrStoreWaiting
	}

	return store.Set(
		key,
		value,
	) //nolint:wrapcheck // the store that answered already names the failure
}

// Delete implements Store.
func (w *WaitingStore) Delete(key Key) error {
	store := w.answered()
	if store == nil {
		return ErrStoreWaiting
	}

	return store.Delete(key) //nolint:wrapcheck // the store that answered already names the failure
}

// answered returns the store without holding the lock during its calls, which can take long.
func (w *WaitingStore) answered() Store {
	w.mu.RLock()
	defer w.mu.RUnlock()

	return w.store
}

var _ Store = (*WaitingStore)(nil)
