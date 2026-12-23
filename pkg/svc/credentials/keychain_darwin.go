package credentials

import (
	"context"
	"os/exec"
	"time"
)

const keychainQueryTimeout = 5 * time.Second

// hasSystemStore reports whether macOS has a default keychain for this user. Writing without one, such as
// with a temporary home directory, makes macOS offer to reset the user's keychains. This query only reads.
func hasSystemStore() bool {
	ctx, cancel := context.WithTimeout(context.Background(), keychainQueryTimeout)
	defer cancel()

	return exec.CommandContext(ctx, "/usr/bin/security", "default-keychain").Run() == nil
}
