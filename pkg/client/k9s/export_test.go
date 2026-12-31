package k9s

// SilenceKlogForTest exposes the unexported silenceKlog helper to tests in
// this package's _test variant. Production code should never call this.
func SilenceKlogForTest() {
	silenceKlog()
}

// StateFolder exposes where the k9s library puts its logs.
func StateFolder(goos, home, xdgStateHome string) string {
	return stateFolder(goos, home, xdgStateHome)
}
