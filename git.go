package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// forHook returns a git that runs in the worktree at abs, the way git runs a
// post-checkout hook for "git worktree add": the environment loses GIT_DIR and
// GIT_WORK_TREE (builtin/worktree.c:576-588), so git finds the worktree from
// the working directory.
func (g git) forHook(abs string) git {
	g.dir = abs
	g.env = dropEnv(g.environ(), "GIT_DIR", "GIT_WORK_TREE")

	return g
}

// at returns a git that runs in dir and keeps g's environment. A relative
// GIT_DIR or GIT_WORK_TREE names a path from g's working directory, and would
// name another one from dir, so at makes it absolute first.
func (g git) at(dir string) git {
	env, changed := absoluteRepoPaths(g.environ(), g.dir)
	if changed {
		g.env = env
	}

	g.dir = dir

	return g
}

// absoluteRepoPaths returns environ with relative values of GIT_DIR and
// GIT_WORK_TREE joined to base, or to this process's working directory when base
// is empty, and reports whether it changed one.
func absoluteRepoPaths(environ []string, base string) ([]string, bool) {
	env := slices.Clone(environ)
	changed := false

	for num, kv := range env {
		key, value, _ := strings.Cut(kv, "=")
		if key != "GIT_DIR" && key != "GIT_WORK_TREE" || value == "" || filepath.IsAbs(value) {
			continue
		}

		abs, err := filepath.Abs(filepath.Join(base, value))
		if err != nil {
			continue
		}

		env[num], changed = key+"="+abs, true
	}

	return env, changed
}

// inWorktree returns a git that targets the worktree at abs, an absolute path.
// It sets the same GIT_DIR and GIT_WORK_TREE that "git worktree add" gives its
// own child processes (builtin/worktree.c:550-551).
func (g git) inWorktree(abs string) git {
	g.dir = abs
	g.env = worktreeEnv(g.environ(), abs)

	return g
}

// environ returns the environment that g's commands start from.
func (g git) environ() []string {
	if g.env != nil {
		return g.env
	}

	return os.Environ()
}

// worktreeEnv returns environ with GIT_DIR and GIT_WORK_TREE pointing at the
// worktree at abs. GIT_DIR names the ".git" file of a linked worktree, which git
// follows.
//
// GIT_INDEX_FILE is dropped as a guard. "add" passes through to git whenever it
// is set, because git's own checkout would then write the new worktree's index
// to that file, so no worktree command of "add" runs with it. A command that
// targets a worktree must still never touch an index that belongs to another
// repository, and the guard keeps that true for later callers.
func worktreeEnv(environ []string, abs string) []string {
	env := dropEnv(environ, "GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE")

	return append(env, "GIT_DIR="+filepath.Join(abs, ".git"), "GIT_WORK_TREE="+abs)
}

// dropEnv returns environ without the variables named by keys.
func dropEnv(environ []string, keys ...string) []string {
	kept := make([]string, 0, len(environ))

	for _, kv := range environ {
		key, _, _ := strings.Cut(kv, "=")
		if !slices.Contains(keys, key) {
			kept = append(kept, kv)
		}
	}

	return kept
}

// cancelGrace is how long a child gets to exit after its context is canceled
// before it is killed.
const cancelGrace = 10 * time.Second

// command builds the child process. When ctx is canceled by a signal, the child
// gets the same signal, as it would from the terminal, so that git can clean up
// after itself; any other cancellation kills it. A caller that must let git
// finish, such as the one that makes the worktree, passes a ctx that the first
// signal doesn't cancel.
//
//nolint:gosec // g.bin comes from GIT_EXEC_PATH or PATH, as for any git wrapper, and args are built by this program.
func (g git) command(ctx context.Context, args []string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, g.bin, args...)
	cmd.Dir = g.dir
	cmd.Env = g.env
	cmd.Cancel = func() error { return cancelProcess(cmd.Process, ctx) }
	cmd.WaitDelay = cancelGrace

	return cmd
}

// query runs git and returns its stdout. The caller never sees git's stderr
// directly: a failure folds it into the returned error, so internal queries
// such as rev-parse in a bare repo stay silent.
func (g git) query(ctx context.Context, args ...string) ([]byte, error) {
	return g.queryInput(ctx, nil, args...)
}

// queryInput is query with stdin as git's standard input. A nil stdin is empty.
func (g git) queryInput(ctx context.Context, stdin io.Reader, args ...string) ([]byte, error) {
	var stdout, stderr bytes.Buffer

	cmd := g.command(ctx, args)
	cmd.Stdin = stdin
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err := cmd.Run()
	if err != nil {
		return nil, fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, bytes.TrimSpace(stderr.Bytes()))
	}

	return stdout.Bytes(), nil
}

// run runs git with this process's stdin, stdout and stderr, for commands whose
// output the user sees. A nonzero exit returns an *exitError.
func (g git) run(ctx context.Context, args ...string) error {
	cmd := g.command(ctx, args)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr

	err := cmd.Run()

	// os/exec reports a canceled ctx even for a child that exited 0 after it got
	// the signal, or that had exited but wasn't reaped yet. The exit status is
	// what says whether git succeeded: a "worktree add" that exited 0 made the
	// worktree.
	if err == nil || cmd.ProcessState != nil && cmd.ProcessState.Success() {
		return nil
	}

	if exit, ok := errors.AsType[*exec.ExitError](err); ok {
		return &exitError{args: strings.Join(args, " "), code: exitStatus(exit)}
	}

	return fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
}

// splitNUL yields the records of NUL-terminated output, as printed by git's -z
// options. The empty string after the final terminator is not a record, but
// empty records in the middle are: "worktree list --porcelain -z" separates
// worktrees with one.
func splitNUL(out []byte) iter.Seq[[]byte] {
	return func(yield func([]byte) bool) {
		if len(out) == 0 {
			return
		}

		for rec := range bytes.SplitSeq(bytes.TrimSuffix(out, []byte{0}), []byte{0}) {
			if !yield(rec) {
				return
			}
		}
	}
}
