//go:build !windows

package main

import (
	"os/signal"
	"syscall"
)

// allowBackgroundOutput lets a background process print. A terminal can be set to stop one that does.
func allowBackgroundOutput() {
	signal.Ignore(syscall.SIGTTOU)
}
