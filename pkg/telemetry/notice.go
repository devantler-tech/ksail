package telemetry

import (
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/spf13/cobra"
)

const (
	ciEnvVar = "CI"

	notice = `
KSail can send Devantler Tech, who makes it, a count of the commands you use and
whether they work. This helps us improve KSail. It is off, and stays off unless
you turn it on with: ksail telemetry on

What is sent: https://ksail.devantler.tech/configuration/usage-counts/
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

	if !client.CanSend() || client.doNotTrack() {
		return false
	}

	_, isOperation := r.event(executed, err)

	return isOperation
}

// rememberNotice fails when the setting exists, so it can never replace a choice.
func (c *Client) rememberNotice() error {
	err := os.MkdirAll(filepath.Dir(c.SettingPath), settingDirMode)
	if err != nil {
		return fmt.Errorf("create the settings directory: %w", err)
	}

	file, err := os.OpenFile(c.SettingPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, settingFileMode)
	if err != nil {
		return fmt.Errorf("create the telemetry setting: %w", err)
	}

	_, err = file.WriteString(settingNoticed + "\n")
	if err != nil {
		_ = file.Close()

		return fmt.Errorf("store the telemetry setting: %w", err)
	}

	err = file.Close()
	if err != nil {
		return fmt.Errorf("store the telemetry setting: %w", err)
	}

	return nil
}
