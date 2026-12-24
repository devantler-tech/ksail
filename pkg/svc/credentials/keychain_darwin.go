package credentials

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"strings"
	"time"
)

const (
	keychainQueryTimeout = 5 * time.Second
	// macOS answers in English whatever the language of the user is.
	noDefaultKeychain = "A default keychain could not be found"
)

// hasSystemStore reports whether macOS has a default keychain for this user. Writing without one, such as
// with a temporary home directory, makes macOS offer to reset the user's keychains. This query only reads.
// Only a clear "no" counts: an answer without a keychain, or one whose file is gone. When the query itself
// fails, the trial write decides, as on other systems.
func hasSystemStore() bool {
	ctx, cancel := context.WithTimeout(context.Background(), keychainQueryTimeout)
	defer cancel()

	output, err := exec.CommandContext(ctx, "/usr/bin/security", "default-keychain").Output()
	if err != nil {
		var refusal *exec.ExitError

		return !errors.As(err, &refusal) ||
			!strings.Contains(string(refusal.Stderr), noDefaultKeychain)
	}

	// The answer is the path of the keychain between quotes, with spaces around it.
	path := strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(string(output)), `"`), `"`)

	_, err = os.Stat(path)

	return !errors.Is(err, fs.ErrNotExist)
}
