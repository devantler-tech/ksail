package errorhandler

import (
	"errors"
	"io/fs"
	"strings"

	"github.com/devantler-tech/ksail/v7/pkg/addressmask"
	docker "github.com/docker/docker/client"
	"github.com/spf13/cobra"
)

// unknownCommandPrefix starts the error Cobra returns for an unknown command.
// Cobra adds its usage hint to the error line it prints, not to the error, so the hint
// has to be restored here now that the line is silenced.
const unknownCommandPrefix = "unknown command "

const (
	noDockerPrefix  = "Cannot connect to the Docker daemon at "
	startDockerHint = "Start Docker. If it already runs, set DOCKER_HOST to its address."
)

// Executor type.

// Executor coordinates Cobra execution, streaming stderr live and returning the failure as a CommandError.
type Executor struct{}

// NewExecutor constructs an Executor.
func NewExecutor() *Executor {
	return &Executor{}
}

// Execute runs the provided command. It returns nil on success, or a *CommandError
// carrying the original error to preserve error-chain semantics.
//
// Anything the command writes to stderr reaches the real stderr while the command
// runs, on every exit path, so a long-running command's notices are seen in time.
// Publicly routable addresses are masked on the way, because stderr reaches the same
// public logs as a failed command's error; the operator opts back in through
// addressmask.ShowAddressesEnvVar.
//
// Cobra's own "Error: <err>" line is silenced, because the returned error carries the
// same text and the entrypoint prints it once. A custom exit-code result (e.g.
// DriftExitError from `cluster diff --exit-code`) prints no error at all.
func (e *Executor) Execute(cmd *cobra.Command) error {
	_, err := e.ExecuteC(cmd)

	return err
}

// ExecuteC is Execute, and also returns the command that ran.
func (e *Executor) ExecuteC(cmd *cobra.Command) (*cobra.Command, error) {
	if cmd == nil {
		return nil, nil //nolint:nilnil // Without a command, nothing ran and nothing failed.
	}

	originalErrWriter := cmd.ErrOrStderr()
	liveErrWriter := addressmask.New().Writer(originalErrWriter)

	cmd.SetErr(liveErrWriter)
	defer cmd.SetErr(originalErrWriter)

	root := cmd.Root()
	silenceErrors := root.SilenceErrors
	root.SilenceErrors = true

	defer func() { root.SilenceErrors = silenceErrors }()

	executed, err := cmd.ExecuteC()

	// The end of a last partial line must be out before the caller prints the error.
	addressmask.Flush(liveErrWriter)

	if err == nil {
		return executed, nil
	}

	if !silenceErrors && strings.HasPrefix(err.Error(), unknownCommandPrefix) {
		return executed, &CommandError{
			cause: err,
			hint:  "Run '" + executed.CommandPath() + " --help' for usage.",
		}
	}

	return executed, &CommandError{cause: err, summary: dockerSummary(err)}
}

// dockerSummary puts the reason first when Docker does not run on the user's computer, and keeps the
// full error below it, because a command can fail after it already changed something. It returns an
// empty string for every other error. That includes a Docker reached over the network: it can be one
// that KSail runs inside a cluster, and then starting Docker here does not help.
func dockerSummary(err error) string {
	details := err.Error()

	if !docker.IsErrConnectionFailed(err) {
		return ""
	}

	// Several joined errors do not unwrap to one, so they are printed as they are.
	for next := errors.Unwrap(err); docker.IsErrConnectionFailed(next); next = errors.Unwrap(err) {
		err = next
	}

	message := err.Error()
	if pipe := missingPipe(err); pipe != "" {
		message = noDockerPrefix + "npipe://" + pipe + ". Is the docker daemon running?"
	}

	local := strings.HasPrefix(message, noDockerPrefix+"unix://") ||
		strings.HasPrefix(message, noDockerPrefix+"npipe://")

	if !local {
		return ""
	}

	if message == details {
		return message + "\n" + startDockerHint
	}

	return message + "\n" + startDockerHint + "\nDetails: " + details
}

// missingPipe returns the path of the Windows pipe that does not exist because Docker is stopped, or
// an empty string. The Docker client reports this case as a failed open and never says that it cannot
// connect. The system's own text is translated, so the check uses the kind of error instead.
func missingPipe(err error) string {
	var open *fs.PathError
	if !errors.As(err, &open) || !errors.Is(open, fs.ErrNotExist) ||
		!strings.HasPrefix(open.Path, "//./pipe/") {
		return ""
	}

	return open.Path
}

// CommandError type.

// CommandError represents a Cobra execution failure.
type CommandError struct {
	cause error
	hint  string
	// summary is the whole message when it is set. Unwrap still returns the cause.
	summary string
}

// Error implements the error interface.
func (e *CommandError) Error() string {
	if e == nil || e.cause == nil {
		return ""
	}

	if e.summary != "" {
		return e.summary
	}

	if e.hint != "" {
		return e.cause.Error() + "\n" + e.hint
	}

	return e.cause.Error()
}

// Unwrap exposes the underlying cause for errors.Is/errors.As consumers.
func (e *CommandError) Unwrap() error {
	if e == nil {
		return nil
	}

	return e.cause
}
