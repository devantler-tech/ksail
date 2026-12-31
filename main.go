// Package main is the entry point for the KSail application.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime/debug"

	"github.com/devantler-tech/ksail/v7/internal/buildmeta"
	"github.com/devantler-tech/ksail/v7/pkg/addressmask"
	"github.com/devantler-tech/ksail/v7/pkg/cli/cmd"
	"github.com/devantler-tech/ksail/v7/pkg/client/k9s"
	"github.com/devantler-tech/ksail/v7/pkg/client/klogutil"
	"github.com/devantler-tech/ksail/v7/pkg/client/kubectl"
	"github.com/devantler-tech/ksail/v7/pkg/notify"
	"github.com/devantler-tech/ksail/v7/pkg/telemetry"
	"github.com/devantler-tech/ksail/v7/pkg/tracing"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

func main() {
	k9s.GiveStateFolder()

	exitCode := runSafely(os.Args[1:], runWithArgs, os.Stderr)

	if exitCode != 0 {
		os.Exit(exitCode)
	}
}

//nolint:nonamedreturns // Named return simplifies panic recovery logic.
func runSafely(args []string, runner func([]string) int, errWriter io.Writer) (exitCode int) {
	defer func() {
		if r := recover(); r != nil {
			// A panic value can quote a server address just as an error can.
			panicMessage := addressmask.New().Mask(
				fmt.Sprintf("panic recovered: %v\n%s", r, debug.Stack()),
			)
			notify.WriteMessage(notify.Message{
				Type:    notify.ErrorType,
				Content: panicMessage,
				Writer:  errWriter,
			})

			exitCode = 1
		}
	}()

	exitCode = runner(args)

	return exitCode
}

// exitCodeFromError extracts a KSail-specific exit code from err if it
// implements KSailExitCode() int, returning (code, true). This intentionally
// uses a KSail-specific method name to avoid matching stdlib *exec.ExitError,
// which also implements ExitCode() int but represents real subprocess failures.
// Otherwise it returns (0, false).
func exitCodeFromError(err error) (int, bool) {
	type KSailExitCoder interface {
		KSailExitCode() int
	}

	var exitCoder KSailExitCoder
	if errors.As(err, &exitCoder) {
		return exitCoder.KSailExitCode(), true
	}

	return 0, false
}

func runWithArgs(args []string) int {
	// Silence client-go's klog output so internal retry/connection errors
	// (e.g. discovery "Unhandled Error" lines) never leak into command output.
	klogutil.Silence()

	rootCmd := cmd.NewRootCmd(buildmeta.Version, buildmeta.Commit, buildmeta.Date)
	rootCmd.SetArgs(args)

	ctx, traced := tracing.Start(context.Background(), buildmeta.Version)
	rootCmd.SetContext(ctx)

	run := telemetry.NewClient(buildmeta.Version, buildmeta.TelemetryEndpoint).StartRun(rootCmd)

	finish := func(executed *cobra.Command, err error) {
		run.Finish(executed, err)
		traced.Finish(executed, err)
	}

	kubectl.BeforeExit(func(err error) {
		executed, _, _ := rootCmd.Find(args)
		finish(executed, err)
	})

	executed, err := cmd.ExecuteC(rootCmd)
	exitCode := report(rootCmd, err)

	// Everything the user waits for is done by now.
	finish(executed, err)

	if hasTerminal() {
		allowBackgroundOutput()
		run.Notice(executed, err, os.Stderr)
	}

	return exitCode
}

// hasTerminal reports whether a person sees this command's output. With a pipe or a file on one of the streams,
// the notice could disturb another program or never be seen.
func hasTerminal() bool {
	for _, stream := range []*os.File{os.Stdin, os.Stdout, os.Stderr} {
		if !term.IsTerminal(int(stream.Fd())) {
			return false
		}
	}

	return true
}

// report prints a failed command's error and returns the exit code.
func report(rootCmd *cobra.Command, err error) int {
	if err != nil {
		// Check if this is an error with a custom exit code (e.g., DriftExitError).
		// This allows commands to return non-standard exit codes without coupling the
		// entrypoint to specific command types.
		if code, ok := exitCodeFromError(err); ok {
			// Custom exit codes (e.g., 2 for drift detected) are valid results,
			// not errors to print to stderr.
			return code
		}

		// For actual errors, print and return exit code 1.
		notify.Errorf(rootCmd.ErrOrStderr(), "%s", failureText(err))

		return 1
	}

	return 0
}

// failureText returns what to print for a failed command. An error often quotes
// the address of the server it could not reach, and a failed run's output is
// routinely captured by public CI logs and by the assistants that run KSail as
// a tool, so publicly routable addresses are taken out of it for every command
// unless the operator opted back in through addressmask.ShowAddressesEnvVar.
// The error itself is left as it is.
func failureText(err error) string {
	return addressmask.New().Mask(err.Error())
}
