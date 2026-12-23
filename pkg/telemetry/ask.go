package telemetry

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

const (
	ciEnvVar = "CI"

	// askTimeout ends the question when nobody is there to answer it.
	askTimeout = 30 * time.Second

	question = `
KSail can count which commands are used and whether they work, and send that to
Devantler Tech, who makes KSail. It helps us improve what people use and fix what
fails. It never sends names, paths, configuration or error text.

Read more: https://ksail.devantler.tech/configuration/usage-counts/

May KSail send these counts? Type yes or no: `

	answerYes = "\nThank you. Turn it off at any time with: ksail telemetry off\n"
	answerNo  = "\nKSail sends nothing and will not ask again. Turn it on at any time with: ksail telemetry on\n"
)

// Terminal is where a person can be asked.
type Terminal struct {
	// Interactive is whether a person can see the question and type an answer.
	Interactive bool
	In          io.Reader
	Out         io.Writer
	// Timeout is how long to wait for the answer. Zero means the default.
	Timeout time.Duration
}

// Ask asks the user once whether KSail may send counts. Call it after everything else, because it waits
// for an answer. The answer applies from the next command.
func (r *Run) Ask(executed *cobra.Command, err error, terminal Terminal) {
	// The question must never change how a command ends.
	defer func() { _ = recover() }()

	if !terminal.Interactive || !r.mayAsk(executed, err) {
		return
	}

	// Remember the question before waiting. It then comes only once, also when the user closes the window.
	// Without a place to remember it, it would come after every command.
	if r.client.store(settingAsked) != nil {
		return
	}

	_, _ = fmt.Fprint(terminal.Out, question)

	accepted := readAnswer(terminal)

	if r.client.Set(accepted) == nil && accepted {
		_, _ = fmt.Fprint(terminal.Out, answerYes)

		return
	}

	_, _ = fmt.Fprint(terminal.Out, answerNo)
}

func (r *Run) mayAsk(executed *cobra.Command, err error) bool {
	client := r.client

	// Another interface or a script started this command, so nobody expects a question.
	if err != nil || client.Getenv(startedByEnvVar) != "" || client.Getenv(ciEnvVar) != "" {
		return false
	}

	if !client.CanSend() || client.doNotTrack() {
		return false
	}

	_, statErr := os.Stat(client.SettingPath)
	if !errors.Is(statErr, os.ErrNotExist) {
		return false
	}

	_, isOperation := r.event(executed, err)

	return isOperation
}

// readAnswer reports whether the user typed yes. Consent must be a clear choice, so everything else means no.
func readAnswer(terminal Terminal) bool {
	answer := make(chan string, 1)

	// Reading cannot be interrupted. The process ends right after, and this with it.
	go func() {
		line, _ := bufio.NewReader(terminal.In).ReadString('\n')
		answer <- line
	}()

	timeout := terminal.Timeout
	if timeout == 0 {
		timeout = askTimeout
	}

	select {
	case line := <-answer:
		return strings.EqualFold(strings.TrimSpace(line), "yes")
	case <-time.After(timeout):
		return false
	}
}
