package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"strings"

	"go.dw1.io/git-coworktree/internal/reflink" //nolint:depguard // the module's own clone primitive; depguard's default list denies every non-stdlib import.
)

// readUmask returns 0: Windows has no umask, and nothing here uses one.
func readUmask() os.FileMode {
	return 0
}

// dispatch runs the subcommand named by args[0]. "add" and "include" use the
// copy-on-write path when the volume supports block cloning; every other
// subcommand is git's own.
func dispatch(runner git, args []string, umask os.FileMode) error {
	if len(args) > 0 {
		switch args[0] {
		case subAdd:
			return runAdd(runner, args[1:], umask)
		case subInclude:
			return runInclude(runner, args[1:], reflink.CloneTree)
		}
	}

	return execWorktree(runner, args)
}

// execWorktree runs "git worktree <args>" as a child with this process's
// standard streams and environment, and waits for it. Windows can't replace a
// process, so the exit status goes back through an *exitError.
func execWorktree(runner git, args []string) error {
	interrupts := make(chan os.Signal, 1)

	signal.Notify(interrupts, os.Interrupt)
	defer signal.Stop(interrupts)

	argv := append([]string{cmdWorktree}, args...)

	//nolint:gosec // runner.bin is the git binary resolved by newGit.
	cmd := exec.CommandContext(context.Background(), runner.bin, argv...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr

	err := cmd.Run()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return &exitError{args: strings.Join(argv, " "), code: exit.ExitCode()}
	}

	if err != nil {
		return fmt.Errorf("run %s: %w", runner.bin, err)
	}

	return nil
}
