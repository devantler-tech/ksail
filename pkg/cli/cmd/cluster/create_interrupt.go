package cluster

import (
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/notify"
)

// signalExitBase is what shells add to a signal's number for the exit code of a stopped program.
const signalExitBase = 128

// explainStoppedCreate ends KSail with the usual exit code when a signal stops the creation, but
// first says that the cluster is unfinished and how to remove it. The returned function ends the
// watch, and must run before anything else handles the same signals.
//
// Only clusters on the local Docker are watched. A creation at a cloud provider can handle the same
// signals to remove a server that costs money, and exiting here would cut that short.
func explainStoppedCreate(
	out io.Writer,
	provider v1alpha1.Provider,
	clusterName string,
) func() {
	if !provider.NeedsLocalDocker() {
		return func() {}
	}

	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)

	done := make(chan struct{})

	go reportStoppedCreate(out, clusterName, signals, done, os.Exit)

	return func() {
		signal.Stop(signals)
		close(done)
	}
}

func reportStoppedCreate(
	out io.Writer,
	clusterName string,
	signals <-chan os.Signal,
	done <-chan struct{},
	exit func(code int),
) {
	select {
	case received := <-signals:
		_, _ = fmt.Fprintln(out)

		notify.Warningf(out,
			"stopped before cluster %q was finished; "+
				"run 'ksail cluster delete' to remove it, then create it again", clusterName)

		code := signalExitBase + int(syscall.SIGINT)
		if number, ok := received.(syscall.Signal); ok {
			code = signalExitBase + int(number)
		}

		exit(code)
	case <-done:
	}
}
