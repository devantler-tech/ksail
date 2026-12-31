package telemetry

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/devantler-tech/ksail/v7/pkg/fsutil"
	"github.com/spf13/cobra"
)

// UsagePage describes what is counted, who receives it and how to turn it off.
const UsagePage = "https://ksail.devantler.tech/configuration/usage-counts/"

const (
	ciEnvVar = "CI"
	// noticedSuffix names the empty file that remembers the notice. It is not the setting itself, so the notice can
	// never damage or replace a choice, also when two commands run at once.
	noticedSuffix = "-noticed"

	notice = `
KSail can send Devantler Tech, who makes it, a count of the commands you use and
whether they work. This helps us improve KSail. It is off, and stays off unless
you turn it on with: ksail telemetry on

What is sent: ` + UsagePage + `
You will not see this message again.
`
)

// Notice tells the user once, on their terminal, that KSail can send counts and how to turn that on. It
// never asks or waits: a question after a command can take an answer that was meant for something else.
func (r *Run) Notice(executed *cobra.Command, err error, terminal io.Writer) {
	// The notice must never change how a command ends.
	defer func() { _ = recover() }()

	// Without a place to remember the notice, it would come after every command.
	if r.wantsNotice(executed, err) && r.client.rememberNotice() == nil {
		_, _ = fmt.Fprint(terminal, notice)
	}
}

func (r *Run) wantsNotice(executed *cobra.Command, err error) bool {
	client := r.client

	// Another interface or a CI job started this command, so the user may never see the notice.
	if err != nil || client.Getenv(startedByEnvVar) != "" || client.Getenv(ciEnvVar) != "" {
		return false
	}

	if client.SettingPath == "" || !client.CanSend() || client.doNotTrack() {
		return false
	}

	_, statErr := os.Lstat(client.SettingPath)
	if !errors.Is(statErr, fs.ErrNotExist) {
		return false
	}

	_, isOperation := r.event(executed, err)

	return isOperation
}

// rememberNotice succeeds once. It runs before the notice is printed, so an interrupted notice does not come back:
// missing it is better than seeing it after every command.
func (c *Client) rememberNotice() error {
	err := fsutil.MkdirAll(filepath.Dir(c.SettingPath), settingDirMode)
	if err != nil {
		return fmt.Errorf("create the settings directory: %w", err)
	}

	err = fsutil.WithOwner(c.SettingPath+noticedSuffix, func() error {
		file, openErr := os.OpenFile(
			c.SettingPath+noticedSuffix, os.O_WRONLY|os.O_CREATE|os.O_EXCL, settingFileMode,
		)
		if openErr != nil {
			return fmt.Errorf("create the file: %w", openErr)
		}

		return file.Close()
	})
	if err != nil {
		return fmt.Errorf("remember the notice: %w", err)
	}

	return nil
}
