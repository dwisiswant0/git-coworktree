package main

import (
	"context"
	"os"
	"os/exec"
)

func exitStatus(exit *exec.ExitError) int {
	return exit.ExitCode()
}

func cancelProcess(p *os.Process, ctx context.Context) error {
	// Windows has no useful Process.Signal for git cleanup; kill the process
	// tree via Kill. cancelSignal is consulted only for logging symmetry.
	_ = ctx
	return p.Kill()
}
