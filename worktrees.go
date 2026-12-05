package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
)

var errNotRegistered = errors.New("not a registered worktree")

// worktree is one entry of "git worktree list --porcelain -z".
type worktree struct {
	path     string
	head     string
	bare     bool
	prunable bool
}

// listWorktrees is listWorktreesIn for a command that nothing cancels.
func listWorktrees(runner git) ([]worktree, error) {
	return listWorktreesIn(context.Background(), runner)
}

// listWorktreesIn returns the registered worktrees, the main one first. ctx can
// end the git command that lists them.
func listWorktreesIn(ctx context.Context, runner git) ([]worktree, error) {
	out, err := runner.query(ctx, cmdWorktree, "list", "--porcelain", "-z")
	if err != nil {
		return nil, err
	}

	return parseWorktrees(out), nil
}

// parseWorktrees parses "git worktree list --porcelain -z". Each worktree is a
// run of NUL-terminated attribute records that an empty record ends.
func parseWorktrees(out []byte) []worktree {
	var list []worktree

	for rec := range splitNUL(out) {
		key, value, _ := bytes.Cut(rec, []byte(" "))

		switch string(key) {
		case cmdWorktree:
			list = append(list, worktree{path: string(value), head: "", bare: false, prunable: false})
		case "HEAD":
			list[len(list)-1].head = string(value)
		case "bare":
			list[len(list)-1].bare = true
		case "prunable":
			list[len(list)-1].prunable = true
		}
	}

	return list
}

// findCreated returns the registered worktree that is the directory at path,
// which the user gave relative to the working directory. Git resolves that path
// itself, possibly through symlinks, so ask the file system whether an entry is
// the same directory instead of joining strings.
func findCreated(list []worktree, path string) (worktree, error) {
	want, err := os.Stat(path)
	if err != nil {
		return worktree{}, fmt.Errorf("find new worktree: %w", err)
	}

	for _, wt := range list {
		got, err := os.Stat(wt.path)
		if err == nil && os.SameFile(want, got) {
			return wt, nil
		}
	}

	return worktree{}, fmt.Errorf("%w: %s", errNotRegistered, path)
}
