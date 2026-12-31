package k9s

import (
	"path/filepath"

	"github.com/adrg/xdg"
	"github.com/devantler-tech/ksail/v7/pkg/fsutil"
)

// GiveStateFolder gives the folder for k9s logs to the user who ran KSail with sudo. The k9s library
// creates it as soon as KSail starts, also for commands that never open k9s.
func GiveStateFolder() {
	fsutil.GiveFolder(filepath.Join(xdg.StateHome, "k9s"))
}
