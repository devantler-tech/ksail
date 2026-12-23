//go:build !darwin

package credentials

// hasSystemStore reports true because only macOS shows the user a dialog when a write finds no store.
func hasSystemStore() bool { return true }
