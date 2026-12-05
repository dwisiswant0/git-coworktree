package main

import (
	"context"
	"os"
	"strings"
)

// source is the worktree whose files seed a new worktree. Its git carries the
// working directory and environment that target that worktree, so every command
// that reads the source uses it.
type source struct {
	root string
	git  git
}

// topLevel returns the worktree that the user's working directory is in, or ""
// outside one, such as in a bare repository, where git fails. It runs in the
// user's own environment, so "git -C", "git -c" and GIT_DIR apply.
func topLevel(runner git) string {
	out, err := runner.query(context.Background(), "rev-parse", "--show-toplevel")
	if err != nil {
		return ""
	}

	return strings.TrimSuffix(string(out), "\n")
}

// selectSource picks the worktree that seeds created.
//
// toplevel is the worktree the command runs in ("git rev-parse --show-toplevel"),
// or empty when the command runs outside one, such as in a bare repository.
// That worktree is used as it is, with the environment the user gave. Otherwise
// the choice comes from list, git's registered worktrees: prefer one at the same
// HEAD as created, else the first listed one. It must not be bare or prunable,
// must exist on disk, and must not be created itself. The chosen worktree is a
// specific path, so the user's GIT_DIR and GIT_WORK_TREE, which describe some
// other repository, must not reach it.
func selectSource(runner git, toplevel string, list []worktree, created worktree) (source, bool) {
	if toplevel != "" {
		return source{root: toplevel, git: runner.at(toplevel)}, true
	}

	var usable []worktree

	for _, wt := range list {
		if wt.path != created.path && !wt.bare && !wt.prunable && isDir(wt.path) {
			usable = append(usable, wt)
		}
	}

	for _, wt := range usable {
		if wt.head == created.head {
			return fromWorktree(runner, wt), true
		}
	}

	if len(usable) > 0 {
		return fromWorktree(runner, usable[0]), true
	}

	return source{root: "", git: git{bin: "", dir: "", env: nil}}, false
}

func fromWorktree(g git, wt worktree) source {
	return source{root: wt.path, git: g.inWorktree(wt.path)}
}

func isDir(path string) bool {
	info, err := os.Stat(path)

	return err == nil && info.IsDir()
}
