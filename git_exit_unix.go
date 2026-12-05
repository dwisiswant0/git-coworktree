//go:build !windows

package main

import (
	"context"
	"os"
	"os/exec"
	"syscall"
)

func exitStatus(exit *exec.ExitError) int {
	if status, ok := exit.Sys().(syscall.WaitStatus); ok && status.Signaled() {
		return shellSignalBase + int(status.Signal())
	}
	return exit.ExitCode()
}

func cancelProcess(p *os.Process, ctx context.Context) error {
	return p.Signal(cancelSignal(ctx))
}
