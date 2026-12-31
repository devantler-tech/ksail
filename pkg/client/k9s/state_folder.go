package k9s

import (
	"os"
	"path/filepath"
	"runtime"

	"github.com/devantler-tech/ksail/v7/pkg/fsutil"
)

// GiveStateFolder gives the folder for k9s logs to the user who ran KSail with sudo. The k9s library
// creates it as soon as KSail starts, also for commands that never open k9s.
func GiveStateFolder() {
	home, err := os.UserHomeDir()
	if err == nil {
		fsutil.GiveFolder(stateFolder(runtime.GOOS, home, os.Getenv("XDG_STATE_HOME")))
	}
}

// stateFolder is where the k9s library puts its logs, by the rules of the xdg library it uses.
func stateFolder(goos, home, xdgStateHome string) string {
	state := filepath.Join(home, ".local", "state")

	switch {
	case filepath.IsAbs(xdgStateHome):
		state = xdgStateHome
	case goos == "darwin":
		state = filepath.Join(home, "Library", "Application Support")
	}

	return filepath.Join(state, "k9s")
}
