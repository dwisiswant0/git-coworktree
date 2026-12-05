package main_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// These tests run the binary on Windows. Add/include use the CoW path when the
// volume supports block cloning; other subcommands still call git worktree.

// TestMain builds git-coworktree once. Prepended to PATH, the binary makes
// "git coworktree" run the code under test, and git sets GIT_EXEC_PATH for it as
// it does for a user.
func TestMain(m *testing.M) {
	os.Exit(runTests(m))
}

func runTests(m *testing.M) int {
	dir, err := os.MkdirTemp("", "git-coworktree-bin-")
	if err != nil {
		fmt.Fprintln(os.Stderr, "create bin dir:", err)

		return 1
	}

	defer func() { _ = os.RemoveAll(dir) }()

	//nolint:gosec // The arguments are constants and a directory this test created.
	build := exec.CommandContext(context.Background(), "go", "build", "-o", filepath.Join(dir, "git-coworktree.exe"), ".")
	build.Stdout = os.Stdout
	build.Stderr = os.Stderr

	err = build.Run()
	if err != nil {
		fmt.Fprintln(os.Stderr, "build git-coworktree:", err)

		return 1
	}

	// The tests need no config of the machine's user: a commit needs an identity,
	// and the branch name decides what "git init" creates.
	config := filepath.Join(dir, "gitconfig")

	settings := "[user]\n\tname = test\n\temail = test@example.com\n[init]\n\tdefaultBranch = main\n"

	err = os.WriteFile(config, []byte(settings), 0o600)
	if err != nil {
		fmt.Fprintln(os.Stderr, "write git config:", err)

		return 1
	}

	for key, value := range map[string]string{
		"GIT_CONFIG_GLOBAL":   config,
		"GIT_CONFIG_NOSYSTEM": "1",
		"PATH":                dir + string(os.PathListSeparator) + os.Getenv("PATH"),
	} {
		err = os.Setenv(key, value)
		if err != nil {
			fmt.Fprintln(os.Stderr, "set", key+":", err)

			return 1
		}
	}

	return m.Run()
}

// result is what a command printed and the status it exited with.
type result struct {
	stdout string
	stderr string
	code   int
}

// gitIn runs git in dir.
func gitIn(t *testing.T, dir string, args ...string) result {
	t.Helper()

	var stdout, stderr bytes.Buffer

	//nolint:gosec // The arguments are constants in these tests.
	cmd := exec.CommandContext(t.Context(), "git", args...)
	cmd.Dir = dir
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err := cmd.Run()
	if exit, ok := errors.AsType[*exec.ExitError](err); ok {
		return result{stdout.String(), stderr.String(), exit.ExitCode()}
	}

	if err != nil {
		t.Fatalf("run git %v: %v", args, err)
	}

	return result{stdout.String(), stderr.String(), 0}
}

// newRepo returns a repository with one commit, whose file is "file".
func newRepo(t *testing.T) string {
	t.Helper()

	repo := filepath.Join(t.TempDir(), "repo")

	err := os.Mkdir(repo, 0o700)
	if err != nil {
		t.Fatal(err)
	}

	err = os.WriteFile(filepath.Join(repo, "file"), []byte("content\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	for _, args := range [][]string{{"init", "-q"}, {"add", "file"}, {"commit", "-q", "-m", "first"}} {
		got := gitIn(t, repo, args...)
		if got.code != 0 {
			t.Fatalf("git %v: %+v", args, got)
		}
	}

	return repo
}

func TestList(t *testing.T) {
	t.Parallel()

	repo := newRepo(t)
	want := gitIn(t, repo, "worktree", "list")

	got := gitIn(t, repo, "coworktree", "list")
	if got != want || got.code != 0 || got.stdout == "" {
		t.Errorf("git coworktree list: got %+v, want %+v", got, want)
	}
}

func TestFailureStatus(t *testing.T) {
	t.Parallel()

	repo := newRepo(t)
	want := gitIn(t, repo, "worktree", "frobnicate")

	got := gitIn(t, repo, "coworktree", "frobnicate")
	if got != want || got.code == 0 {
		t.Errorf("git coworktree frobnicate: got %+v, want %+v", got, want)
	}
}

func TestAdd(t *testing.T) {
	t.Parallel()

	repo := newRepo(t)

	got := gitIn(t, repo, "coworktree", "add", "../linked")
	if got.code != 0 {
		t.Fatalf("git coworktree add: %+v", got)
	}

	//nolint:gosec // The path is in a directory that this test created.
	content, err := os.ReadFile(filepath.Join(repo, "..", "linked", "file"))
	if err != nil || string(content) != "content\n" {
		t.Errorf("file in the new worktree: %q, %v", content, err)
	}

	// git prints the path with slashes, and may expand a short name in it, so
	// compare the last element.
	list := gitIn(t, repo, "worktree", "list", "--porcelain")
	if list.code != 0 || !strings.Contains(list.stdout, "/linked\n") {
		t.Errorf("git worktree list doesn't show the new worktree: %+v", list)
	}
}

func TestIncludeRequiresWorktreeInclude(t *testing.T) {
	t.Parallel()

	repo := newRepo(t)

	got := gitIn(t, repo, "coworktree", "include")
	// Without .worktreeinclude, include should fail with a usage/path error,
	// not the old hard-coded "not supported on Windows" message.
	if got.code == 0 {
		t.Fatalf("git coworktree include: expected failure, got %+v", got)
	}
	if strings.Contains(got.stderr, "not supported on Windows") {
		t.Errorf("include still reports Windows-unsupported: %+v", got)
	}
}
