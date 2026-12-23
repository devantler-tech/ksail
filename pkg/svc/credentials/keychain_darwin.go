package credentials

import (
	"context"
	"errors"
	"os/exec"
	"time"
)

const keychainQueryTimeout = 5 * time.Second

// hasSystemStore reports whether macOS has a default keychain for this user. Writing without one, such as
// with a temporary home directory, makes macOS offer to reset the user's keychains. This query only reads.
// Only its clear "no" counts. When the query itself fails, the trial write decides, as on other systems.
func hasSystemStore() bool {
	ctx, cancel := context.WithTimeout(context.Background(), keychainQueryTimeout)
	defer cancel()

	var refusal *exec.ExitError

	err := exec.CommandContext(ctx, "/usr/bin/security", "default-keychain").Run()

	return !errors.As(err, &refusal) || !refusal.Exited()
}
