//go:build !windows

package main_test

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// indexHookRuns returns how many times the hook of withIndexHook ran in the sandbox.
func indexHookRuns(t *testing.T, sbx *sandbox) int {
	t.Helper()

	log, err := os.ReadFile(sbx.path(indexHookLog))
	if errors.Is(err, fs.ErrNotExist) {
		return 0
	}

	if err != nil {
		t.Fatal(err)
	}

	return strings.Count(string(log), "\n")
}

// changedBranch is the branch of setupNoOverlap whose files all differ from main's.
const changedBranch = "changed"

// setupNoOverlap makes changedBranch a commit that changes every file of main, so
// that no file of the source is one that changedBranch has unchanged.
func setupNoOverlap(t *testing.T, sbx *sandbox) {
	t.Helper()

	sbx.git(t, ".", "init", "-q", "-b", "main", "repo")
	sbx.write(t, "repo/a.txt", "a\n", perm644)
	sbx.write(t, "repo/dir/b.txt", "b\n", perm644)
	commitAll(t, sbx, "main")

	sbx.git(t, "repo", "checkout", "-q", "-b", changedBranch)
	sbx.write(t, "repo/a.txt", "a, changed\n", perm644)
	sbx.write(t, "repo/dir/b.txt", "b, changed\n", perm644)
	commitAll(t, sbx, changedBranch)
	sbx.git(t, "repo", "checkout", "-q", "main")
}

// garbledCheckWrapper is a git that runs the real one, and appends bytes to the
// output of "ls-files -s --debug", the check by git that follows the patch of the
// index, so that the check fails to parse it. %s is the path of the real git.
const garbledCheckWrapper = `#!/bin/sh
unset GIT_EXEC_PATH
if [ "$1" = ls-files ] && [ "$2" = -s ] && [ "$3" = --debug ]; then
	"%[1]s" "$@"
	status=$?
	printf 'garbled'
	exit $status
fi
exec "%[1]s" "$@"
`

// withGarbledCheck returns a setup that runs setup, then adds the git of
// garbledCheckWrapper to "wrapper", for garbledCheckEnv to put first.
func withGarbledCheck(setup func(*testing.T, *sandbox)) func(*testing.T, *sandbox) {
	return func(t *testing.T, sbx *sandbox) {
		t.Helper()

		setup(t, sbx)

		realGit, err := exec.LookPath("git")
		if err != nil {
			t.Fatal(err)
		}

		sbx.write(t, "wrapper/git", fmt.Sprintf(garbledCheckWrapper, realGit), perm755)
	}
}

func garbledCheckEnv(sbx *sandbox) []string {
	return []string{"GIT_EXEC_PATH=" + sbx.path("wrapper")}
}

// patchIndexOff turns off the patch of the index, so that git's refresh records the clones.
const patchIndexOff = "coworktree.patchIndex=false"

// autocrlfOn makes checkout write text files with CRLF line endings.
const autocrlfOn = "core.autocrlf=true"

// nativeIndexHookRuns is how often "git worktree add" runs the post-index-change
// hook in every case below: the "reset --hard" that ends it writes the index once.
const nativeIndexHookRuns = 1

// TestAddRunsThePostIndexChangeHook counts the runs of a post-index-change hook
// for "git worktree add" and for "git coworktree add" in identical repositories,
// and requires the counts that the README gives under "Differences from `git
// worktree add`". Each command runs in a sandbox of its own, so each hook log
// counts one command.
func TestAddRunsThePostIndexChangeHook(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name  string
		setup func(*testing.T, *sandbox)
		args  []string
		pre   []string
		// env is added to the environment of coworktree, and not of native git.
		env func(*sandbox) []string
		// want is how often coworktree runs the hook.
		want int
	}{
		// The patch writes the index without the hook: read-tree and reset.
		{"clones recorded by patching the index", setupBasic, []string{pathW}, nil, nil, 2},
		// read-tree, update-index and reset.
		{
			"clones recorded by update-index", setupBasic, []string{pathW},
			[]string{"-c", patchIndexOff}, nil, 3,
		},
		// The patched index fails the check by git, so the commit is read into it
		// again, and update-index and reset follow: read-tree twice, update-index
		// and reset.
		{"patched index fails the check", withGarbledCheck(setupBasic), []string{pathW}, nil, garbledCheckEnv, 4},
		// check-attr finds a conversion on every file, so nothing is cloned and
		// there is nothing to record: read-tree and reset.
		{"files found, none cloned", withAttributes("* text eol=crlf", nil), []string{pathW}, nil, nil, 2},
		// No file of the source is one that the commit has, and read-tree still runs
		// before that is known: read-tree and reset.
		{"no file to clone", setupNoOverlap, []string{"-d", pathW, changedBranch}, nil, nil, 2},
		// Under core.autocrlf=true the commit is still read into the index, but the
		// LF files of setupBasic are no larger than their blobs, so none is cloned:
		// read-tree and reset.
		{
			"LF files under core.autocrlf=true, none cloned", setupBasic, []string{pathW},
			[]string{"-c", autocrlfOn}, nil, 2,
		},
		// The CRLF files are cloned and recorded by patching the index: read-tree
		// and reset.
		{
			"CRLF checkout cloned under core.autocrlf=true", setupCRLFCheckout, []string{pathW},
			[]string{"-c", autocrlfOn}, nil, 2,
		},
		// Without the patch nothing verifies a CRLF-form clone, so none is made:
		// read-tree and reset.
		{
			"CRLF checkout, none cloned without the patch", setupCRLFCheckout, []string{pathW},
			[]string{"-c", autocrlfOn, "-c", patchIndexOff}, nil, 2,
		},
	}

	for _, tcase := range cases {
		t.Run(tcase.name, func(t *testing.T) {
			t.Parallel()

			scen := addScenario(tcase.name, withIndexHook(tcase.setup), tcase.args...).withPre(tcase.pre...)
			native, ours := newSandbox(t, "A"), newSandbox(t, "B")

			scen.setup(t, native)
			scen.setup(t, ours)

			if !canClone(t, ours.root) {
				t.Skipf("%s can't clone files, so add seeds nothing", ours.root)
			}

			for _, run := range []struct {
				scen scenario
				sbx  *sandbox
				sub  string
				want int
			}{
				{scen, native, subWorktree, nativeIndexHookRuns},
				{scen.withEnv(tcase.env), ours, "coworktree", tcase.want},
			} {
				got := run.scen.run(t, run.sbx, run.sub)
				if got.code != 0 {
					t.Fatalf("git %s add failed: %+v", run.sub, got)
				}

				if runs := indexHookRuns(t, run.sbx); runs != run.want {
					t.Errorf("git %s add ran the post-index-change hook %d times, want %d", run.sub, runs, run.want)
				}
			}
		})
	}
}
