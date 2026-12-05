//go:build !windows

package main_test

import (
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
)

// A setup builds one deterministic repository state in a sandbox. Identity and
// dates are fixed, so two sandboxes get the same OIDs.

const (
	perm644 os.FileMode = 0o644
	perm755 os.FileMode = 0o755
)

// bigFile is a tracked file of setupBasic that is 64 KiB. btrfs keeps a file of up
// to 2 KiB inline, in its metadata, where a clone can't share anything, so the
// scenarios that expect clones name this file too: it is large enough to be one
// on any file system.
const bigFile = "big.dat"

// crlfBigFile is a tracked text file large enough not to be stored inline on
// btrfs (see bigFile). setupCRLFCheckout checks it out under core.autocrlf=true,
// so it holds CRLF, and a scenario that expects those clones to share blocks can
// name it. bigFile has no LF, so it is not the CRLF form of its blob and is left
// to git under that setting.
const crlfBigFile = "crlf-big.txt"

// setupBasic creates "repo" with a commit on main, and a branch "other" that
// differs from it in every way a checkout has to reproduce: modified, added and
// removed files, flipped exec bits, and file/symlink and file/directory swaps.
func setupBasic(t *testing.T, sbx *sandbox) {
	t.Helper()

	setupBasicWith(t, sbx)
}

// setupSHA256 is setupBasic in a repository that names its objects with SHA-256.
func setupSHA256(t *testing.T, sbx *sandbox) {
	t.Helper()

	setupBasicWith(t, sbx, "--object-format=sha256")
}

// setupBasicWith is setupBasic with more arguments for "git init".
func setupBasicWith(t *testing.T, sbx *sandbox, initArgs ...string) {
	t.Helper()

	sbx.git(t, ".", append(append([]string{"init", "-q", "-b", "main"}, initArgs...), "repo")...)
	sbx.write(t, "repo/a.txt", "a\n", perm644)
	sbx.write(t, "repo/dir/b.txt", "b\n", perm644)
	sbx.write(t, "repo/bin/run.sh", "#!/bin/sh\n", perm755)
	sbx.symlink(t, "repo/link", "a.txt")
	sbx.write(t, "repo/swap", "regular, then symlink\n", perm644)
	sbx.symlink(t, "repo/sym2", "a.txt")
	sbx.write(t, "repo/thing", "file, then directory\n", perm644)
	sbx.write(t, "repo/dir2/x", "directory, then file\n", perm644)
	sbx.write(t, "repo/flip.txt", "gains exec\n", perm644)
	sbx.write(t, "repo/flip.sh", "#!/bin/sh\n", perm755)
	sbx.write(t, "repo/gone.txt", "removed\n", perm644)
	sbx.write(t, "repo/café/ünï.txt", "unicode\n", perm644)
	sbx.write(t, "repo/.gitignore", "ignored.log\nbuild/\n", perm644)
	sbx.write(t, "repo/"+bigFile, strings.Repeat("0123456789abcdef", 4096), perm644)
	sbx.git(t, "repo", "add", "-A")
	sbx.git(t, "repo", "commit", "-q", "-m", "main")

	sbx.git(t, "repo", "checkout", "-q", "-b", "other")
	sbx.write(t, "repo/a.txt", "a, modified\n", perm644)
	sbx.remove(t, "repo/dir/b.txt")
	sbx.write(t, "repo/new/c.txt", "added\n", perm644)
	sbx.remove(t, "repo/swap")
	sbx.symlink(t, "repo/swap", "a.txt")
	sbx.remove(t, "repo/sym2")
	sbx.write(t, "repo/sym2", "now a regular file\n", perm644)
	sbx.remove(t, "repo/thing")
	sbx.write(t, "repo/thing/x", "inside\n", perm644)
	sbx.remove(t, "repo/dir2")
	sbx.write(t, "repo/dir2", "now a file\n", perm644)
	sbx.write(t, "repo/flip.txt", "gains exec\n", perm755)
	sbx.write(t, "repo/flip.sh", "#!/bin/sh\n", perm644)
	sbx.remove(t, "repo/gone.txt")
	sbx.git(t, "repo", "add", "-A")
	sbx.git(t, "repo", "commit", "-q", "-m", "other")
	sbx.git(t, "repo", "checkout", "-q", "main")
}

// setupDirty adds to setupBasic everything a worktree must not inherit: an
// unstaged change, a staged change, a staged new file, an untracked file and
// ignored files.
func setupDirty(t *testing.T, sbx *sandbox) {
	t.Helper()

	setupBasic(t, sbx)

	sbx.write(t, "repo/a.txt", "unstaged\n", perm644)
	sbx.write(t, "repo/dir/b.txt", "staged\n", perm644)
	sbx.git(t, "repo", "add", "dir/b.txt")
	sbx.write(t, "repo/staged-new.txt", "new\n", perm644)
	sbx.git(t, "repo", "add", "staged-new.txt")
	sbx.write(t, "repo/untracked.txt", "untracked\n", perm644)
	sbx.write(t, "repo/ignored.log", "ignored\n", perm644)
	sbx.write(t, "repo/build/out.o", "ignored\n", perm644)
}

// setupLinked adds to setupBasic a linked worktree "w", and a registered one,
// "gone", whose directory is deleted.
func setupLinked(t *testing.T, sbx *sandbox) {
	t.Helper()

	setupBasic(t, sbx)
	sbx.git(t, "repo", "worktree", "add", "-q", "-b", "wb", "../w")
	sbx.git(t, "repo", "worktree", "add", "-q", "-b", "gb", "../gone")
	sbx.remove(t, "gone")
}

// setupBare clones setupBasic's repository bare, as "bare", and links a
// worktree "lw" to it. The clone has no hooks of its own.
func setupBare(t *testing.T, sbx *sandbox) {
	t.Helper()

	setupBasic(t, sbx)
	sbx.git(t, ".", "clone", "-q", "--bare", "repo", "bare")
	sbx.git(t, "bare", "worktree", "add", "-q", "-b", "lwb", "../lw")
}

// setupRemote adds to setupBasic a remote "origin" with fetched branches,
// including "origin/remoteonly", which has no local branch.
func setupRemote(t *testing.T, sbx *sandbox) {
	t.Helper()

	setupBasic(t, sbx)
	sbx.git(t, "repo", "branch", "remoteonly", "main")
	sbx.git(t, ".", "clone", "-q", "--bare", "repo", "origin.git")
	sbx.git(t, "repo", "remote", "add", "origin", "../origin.git")
	sbx.git(t, "repo", "fetch", "-q", "origin")
	sbx.git(t, "repo", "branch", "-q", "-D", "remoteonly")
}

// setupEmpty creates an empty repository: no commit, no branch.
func setupEmpty(t *testing.T, sbx *sandbox) {
	t.Helper()

	sbx.git(t, ".", "init", "-q", "-b", "main", "repo")
}

// setupBadFilter adds to setupBasic a required smudge filter that fails, so that
// the checkout of any worktree fails. The filter itself is configured per
// command, with -c, so the source is unaffected.
func setupBadFilter(t *testing.T, sbx *sandbox) {
	t.Helper()

	setupBasic(t, sbx)
	sbx.write(t, "repo/.gitattributes", "a.txt filter=bad\n", perm644)
	sbx.git(t, "repo", "add", ".gitattributes")
	sbx.git(t, "repo", "commit", "-q", "-m", "attributes")
}

// hookScript returns a post-checkout hook that logs its working directory,
// arguments and tag to hook.log, its environment to hook-env.log, prints a line,
// and exits with code. The tag tells hooks of different checkouts apart. The
// logs go to logDir. A hook that a commit contains must not name the sandbox, or
// the two sandboxes would commit different blobs, so it passes "..", which is
// the sandbox when the hook runs in a worktree directly below it.
func hookScript(logDir, tag string, code int) string {
	return fmt.Sprintf(`#!/bin/sh
{ echo "hook=%[3]s"; echo "cwd=$(pwd -P)"; echo "argv=$*"; } >> %[1]s/hook.log
env | grep '^GIT_' | grep -v '^GIT_\(AUTHOR\|COMMITTER\|TERMINAL\|EXEC\)' |
  grep -v '^GIT_CONFIG_\(GLOBAL\|NOSYSTEM\)' | sort > %[1]s/hook-env.log
echo "post-checkout %[3]s ran"
exit %[2]d
`, logDir, code, tag)
}

// installHook writes an executable hook at path, relative to the sandbox root.
func installHook(t *testing.T, sbx *sandbox, rel, script string) {
	t.Helper()

	sbx.write(t, rel, script, perm755)
}

// withHook returns a setup that runs setup, then installs a post-checkout hook
// in "repo" that exits with code.
func withHook(setup func(*testing.T, *sandbox), code int) func(*testing.T, *sandbox) {
	return func(t *testing.T, sbx *sandbox) {
		t.Helper()

		setup(t, sbx)
		installHook(t, sbx, "repo/.git/hooks/post-checkout", hookScript(sbx.root, "git", code))
	}
}

// setupHusky is setupBasic with core.hooksPath set to a relative, ignored
// directory that holds the hook, the way husky v9 sets up its hooks. The
// directory is not part of any commit, so a new worktree doesn't have it.
func setupHusky(t *testing.T, sbx *sandbox) {
	t.Helper()

	setupHuskyDir(t, sbx)
	sbx.git(t, "repo", "config", "core.hooksPath", ".husky/_")
}

// setupHuskyDir is setupBasic with the ignored hook directory of setupHusky, but
// without core.hooksPath.
func setupHuskyDir(t *testing.T, sbx *sandbox) {
	t.Helper()

	setupBasic(t, sbx)
	sbx.write(t, "repo/.husky/_/.gitignore", "*\n", perm644)
	installHook(t, sbx, "repo/.husky/_/post-checkout", hookScript(sbx.root, "husky", 0))
}

// setupTrackedHooks is setupBasic with core.hooksPath set to ".githooks", a
// tracked directory whose post-checkout hook differs between main and other.
func setupTrackedHooks(t *testing.T, sbx *sandbox) {
	t.Helper()

	setupBasic(t, sbx)

	for _, branch := range []string{"other", "main"} {
		sbx.git(t, "repo", "checkout", "-q", branch)
		installHook(t, sbx, "repo/.githooks/post-checkout", hookScript("..", "tracked-"+branch, 0))
		sbx.git(t, "repo", "add", ".githooks")
		sbx.git(t, "repo", "commit", "-q", "-m", "hook on "+branch)
	}

	sbx.git(t, "repo", "config", "core.hooksPath", ".githooks")
}

// setupSparse is setupBasic with a cone-mode sparse checkout of "dir".
func setupSparse(t *testing.T, sbx *sandbox) {
	t.Helper()

	setupBasic(t, sbx)
	sbx.git(t, "repo", "sparse-checkout", "set", "--cone", "dir")
}

// setupSubmodule is setupBasic with a submodule at vendor/sub.
func setupSubmodule(t *testing.T, sbx *sandbox) {
	t.Helper()

	setupBasic(t, sbx)
	sbx.git(t, ".", "init", "-q", "-b", "main", "sub")
	sbx.write(t, "sub/s.txt", "s\n", perm644)
	sbx.git(t, "sub", "add", "s.txt")
	sbx.git(t, "sub", "commit", "-q", "-m", "sub")
	sbx.git(t, "repo", "-c", "protocol.file.allow=always", "submodule", "add", "-q", "../sub", "vendor/sub")
	sbx.git(t, "repo", "commit", "-q", "-m", "add submodule")
}

// setupSymlinkTarget is setupBadFilter plus "lnk", a symlink to an existing
// empty directory "target", both beside the repository.
func setupSymlinkTarget(t *testing.T, sbx *sandbox) {
	t.Helper()

	setupBadFilter(t, sbx)

	err := os.MkdirAll(sbx.path("target"), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	sbx.symlink(t, "lnk", "target")
}

// commitAll commits everything in "repo" with the message msg.
func commitAll(t *testing.T, sbx *sandbox, msg string) {
	t.Helper()

	sbx.git(t, "repo", "add", "-A")
	sbx.git(t, "repo", "commit", "-q", "-m", msg)
}

// setupMetadata adds to setupBasic files and directories that git would never
// create as they are: a group-writable file, one with an extended attribute,
// one with a BSD flag (macOS), a directory with mode 0700 and one that is
// setgid (where this user may set that). A clone would copy all of these, so
// seeding must leave them to git, and the new worktree gets git's defaults.
// Files in the odd directories have plain modes themselves, so only the
// directories differ.
func setupMetadata(t *testing.T, sbx *sandbox) {
	t.Helper()

	setupBasic(t, sbx)

	sbx.write(t, "repo/meta/plain.txt", "plain\n", perm644)
	sbx.write(t, "repo/meta/group.txt", "group-writable\n", 0o664)
	sbx.write(t, "repo/meta/xattr.txt", "extended attribute\n", perm644)
	sbx.write(t, "repo/meta/flag.txt", "BSD flag\n", perm644)
	sbx.write(t, "repo/private/inside.txt", "in a private directory\n", perm644)
	sbx.write(t, "repo/setgid/inside.txt", "in a setgid directory\n", perm644)

	setXattr(t, sbx.path("repo/meta/xattr.txt"))
	setNodump(t, sbx.path("repo/meta/flag.txt"))

	for dir, perm := range map[string]os.FileMode{"repo/private": 0o700, "repo/setgid": 0o755 | os.ModeSetgid} {
		err := os.Chmod(sbx.path(dir), perm)
		if err != nil {
			t.Fatal(err)
		}
	}

	commitAll(t, sbx, "metadata")
}

// setupHidden adds to setupBasic two files that the source's index doesn't
// describe: an assume-unchanged file and a skip-worktree file, which is absent
// from the source's directory. The assume-unchanged file has other content of
// the same size, which only the index flag keeps out of the clone.
func setupHidden(t *testing.T, sbx *sandbox) {
	t.Helper()

	setupBasic(t, sbx)

	sbx.git(t, "repo", "update-index", "--assume-unchanged", "a.txt")
	sbx.write(t, "repo/a.txt", "A\n", perm644)

	sbx.git(t, "repo", "update-index", "--skip-worktree", "dir/b.txt")
	sbx.remove(t, "repo/dir/b.txt")
}

// withAttributes returns a setup that commits a .gitattributes file with attrs
// on top of setupBasic, and then the files that extra writes. Files are written
// before the attributes take effect, so the source holds the bytes of the
// blobs.
func withAttributes(attrs string, extra func(t *testing.T, sbx *sandbox)) func(*testing.T, *sandbox) {
	return func(t *testing.T, sbx *sandbox) {
		t.Helper()

		setupBasic(t, sbx)

		if extra != nil {
			extra(t, sbx)
		}

		sbx.write(t, "repo/.gitattributes", attrs+"\n", perm644)
		commitAll(t, sbx, "attributes")
	}
}

// setupCRLFSource commits an LF file under "text=auto eol=lf" the way a user
// does on a CRLF system: the file is written with CRLF, and "git add"
// normalizes the blob to LF while the index records the CRLF file's stat data.
// The source is clean, a refresh in the new worktree accepts a clone of the
// file, and so would git's reset; native git writes LF.
func setupCRLFSource(t *testing.T, sbx *sandbox) {
	t.Helper()

	withAttributes("* text=auto eol=lf", nil)(t, sbx)

	sbx.write(t, "repo/crlf.txt", "one\r\ntwo\r\n", perm644)
	commitAll(t, sbx, "crlf file")
}

// setupCRLFCheckout is setupBasic checked out again under core.autocrlf=true, so
// that its text files hold CRLF while their blobs hold LF, as on a Windows
// checkout. A new worktree under the same setting writes the same bytes.
func setupCRLFCheckout(t *testing.T, sbx *sandbox) {
	t.Helper()

	setupBasic(t, sbx)

	sbx.write(t, "repo/"+crlfBigFile, strings.Repeat("line\n", 4096), perm644)
	commitAll(t, sbx, "large text file")

	// Reset leaves a file alone when its stat matches the index, so the files
	// already in the worktree are removed first, and reset writes them under the
	// setting.
	entries, err := os.ReadDir(sbx.path("repo"))
	if err != nil {
		t.Fatal(err)
	}

	for _, entry := range entries {
		if entry.Name() == ".git" {
			continue
		}

		err = os.RemoveAll(sbx.path("repo/" + entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
	}

	// The setting belongs to the repository, as it does on Windows, so the status
	// that the parity check takes of the source reads its files as the checkout
	// wrote them. Without it, git rehashes each file that the reset wrote in the
	// same second as the index, and reports it modified, so the status would
	// depend on the clock.
	sbx.git(t, "repo", "config", "core.autocrlf", "true")
	sbx.git(t, "repo", "reset", "-q", "--hard")
}

// setupIdent commits a file that "ident" expands on checkout. The source holds
// the unexpanded bytes, and a clone is as large as the blob.
func setupIdent(t *testing.T, sbx *sandbox) {
	t.Helper()

	withAttributes("*.id ident", func(t *testing.T, sbx *sandbox) {
		t.Helper()

		sbx.write(t, "repo/stamp.id", "$Id$\n", perm644)
	})(t, sbx)
}

// setupFilter commits files that the filter "x" converts, with attributes only:
// the command line configures the filter, so the source never ran it. The
// smudge filter upper-cases and the clean filter lower-cases, so a clone of the
// lower-case source passes refresh and has the blob's size.
func setupFilter(t *testing.T, sbx *sandbox) {
	t.Helper()

	withAttributes("*.f filter=x", func(t *testing.T, sbx *sandbox) {
		t.Helper()

		sbx.write(t, "repo/hello.f", "hello\n", perm644)
	})(t, sbx)
}

// filterConfig returns the command-line configuration of the filter "x".
func filterConfig() []string {
	return []string{"-c", "filter.x.smudge=tr a-z A-Z", "-c", "filter.x.clean=tr A-Z a-z"}
}

// setupGitlink adds to setupBasic a submodule's gitlink with its empty
// directory, without a .gitmodules file.
func setupGitlink(t *testing.T, sbx *sandbox) {
	t.Helper()

	setupBasic(t, sbx)

	head := strings.TrimSpace(sbx.git(t, "repo", "rev-parse", "HEAD"))
	sbx.git(t, "repo", "update-index", "--add", "--cacheinfo", "160000,"+head+",vendor/mod")
	sbx.git(t, "repo", "commit", "-q", "-m", "gitlink")

	err := os.MkdirAll(sbx.path("repo/vendor/mod"), 0o750)
	if err != nil {
		t.Fatal(err)
	}
}

// setupCasePairs adds to setupBasic paths that differ only in case. On a
// case-insensitive file system each pair shares one file, and native git
// leaves the last one it writes. The commit is built from blobs, because the
// source can't hold both files there. Besides pairs of files, it has a file and
// a directory with the same name in different case, and two directories that
// differ in case and hold different files.
func setupCasePairs(t *testing.T, sbx *sandbox) {
	t.Helper()

	setupBasic(t, sbx)

	blobs := map[string]string{}

	contents := []string{"upper\n", "lower\n", "dir upper\n", "dir lower\n", "file\n", "in dir\n", "p\n", "q\n"}

	for _, content := range contents {
		blobs[content] = strings.TrimSpace(sbx.gitInput(t, "repo", content, "hash-object", "-w", "--stdin"))
	}

	for path, content := range map[string]string{
		"pairs/Name.txt": "upper\n", "pairs/name.txt": "lower\n", "pairs/Dir/x": "dir upper\n", "pairs/dir/x": "dir lower\n",
		// A file and a directory, and two directories with different files.
		"pairs/Foo": "file\n", "pairs/foo/bar": "in dir\n", "pairs/Mixed/p": "p\n", "pairs/mixed/q": "q\n",
	} {
		sbx.git(t, "repo", "update-index", "--add", "--cacheinfo", "100644,"+blobs[content]+","+path)
	}

	sbx.write(t, "repo/pairs/other.txt", "unrelated\n", perm644)
	sbx.git(t, "repo", "add", "pairs/other.txt")
	sbx.git(t, "repo", "commit", "-q", "-m", "case pairs")
	sbx.git(t, "repo", "reset", "-q", "--hard")
}

// setupDirs adds to setupBasic directories that a whole-directory clone would
// spoil in different ways, beside plain ones that it may clone. After the commit
// the source gets an untracked and an ignored file, an untracked symlink, a
// directory with a BSD flag and one with an extended attribute, and, each in a
// directory that is otherwise plain, a file with an extended attribute, one with
// the user-immutable flag (uchg, macOS only), one with mode 0600 where git gives
// 0644, and one with uncommitted changes. None of them may reach the new
// worktree, and the directories keep git's mode there.
func setupDirs(t *testing.T, sbx *sandbox) {
	t.Helper()

	setupBasic(t, sbx)

	for _, rel := range []string{
		"pure/a.txt", "pure/sub/b.txt", "pure/sub/deep/c.txt", "untracked/t.txt", "linked/l.txt",
		"flagged/f.txt", "attributed/x.txt", "mixed/own.txt", "mixed/clean/y.txt", "mixed/dirty/z.txt",
		"attrfile/plain.txt", "attrfile/x.txt", "lockedfile/f.txt", "modefile/f.txt", "edited/e.txt",
	} {
		sbx.write(t, "repo/"+rel, rel+"\n", perm644)
	}

	commitAll(t, sbx, "directories")

	sbx.write(t, "repo/untracked/new.txt", "untracked\n", perm644)
	sbx.write(t, "repo/untracked/ignored.log", "ignored\n", perm644)
	sbx.write(t, "repo/mixed/dirty/untracked.txt", "untracked\n", perm644)
	sbx.symlink(t, "repo/linked/link", "l.txt")
	setNodump(t, sbx.path("repo/flagged"))
	setXattr(t, sbx.path("repo/attributed"))
	setXattr(t, sbx.path("repo/attrfile/x.txt"))
	setImmutable(t, sbx.path("repo/lockedfile/f.txt"), sbx.path("w/lockedfile/f.txt"))
	sbx.write(t, "repo/edited/e.txt", "changed in the source\n", perm644)

	err := os.Chmod(sbx.path("repo/modefile/f.txt"), 0o600)
	if err != nil {
		t.Fatal(err)
	}
}

// withStaleStat returns a setup that runs setup and then clears the stat data
// that the source's index holds for a.txt: git then can't tell from the file's
// metadata that it is unchanged, and whatever asks whether it is modified has to
// hash it, through its filter. (Rewriting the file did not reliably do it: the
// scenarios that rely on the hash were seen to skip it, when git judged the
// file's stat data unchanged.)
func withStaleStat(setup func(*testing.T, *sandbox)) func(*testing.T, *sandbox) {
	return func(t *testing.T, sbx *sandbox) {
		t.Helper()

		setup(t, sbx)

		oid := strings.TrimSpace(sbx.git(t, "repo", "rev-parse", ":a.txt"))
		sbx.git(t, "repo", "update-index", "--cacheinfo", "100644,"+oid+",a.txt")
	}
}

// withConfig returns a setup that runs setup, then sets the pairs of repository
// settings in "repo". The source's index is already written by then, so the
// settings that decide how a new index is written act on the new worktree.
func withConfig(setup func(*testing.T, *sandbox), pairs ...string) func(*testing.T, *sandbox) {
	return func(t *testing.T, sbx *sandbox) {
		t.Helper()

		setup(t, sbx)

		for pair := range slices.Chunk(pairs, 2) {
			sbx.git(t, "repo", "config", pair[0], pair[1])
		}
	}
}

// withIgnoreStat returns a setup that runs setup and then sets core.ignoreStat
// in the repository, so that every worktree reads it. It comes after the source's
// files are added: entries that git writes under the setting are all
// assume-unchanged, and seeding skips the source's entries tagged "h"
// (parseIndexList), so with the setting first nothing would be seeded. The entries
// that the patch of the index records get the same mark in the new worktree.
func withIgnoreStat(setup func(*testing.T, *sandbox)) func(*testing.T, *sandbox) {
	return withConfig(setup, "core.ignoreStat", "true")
}

// indexHookLog is the file below the sandbox root where the post-index-change hook
// of withIndexHook logs its calls. The scenarios don't compare it: native git runs
// the hook once, for the index that its reset writes, and coworktree also runs it
// for the index that read-tree writes before that, and for each write of a fallback.
const indexHookLog = "index-hook.log"

// withIndexHook returns a setup that runs setup, then installs an executable
// post-index-change hook in "repo".
func withIndexHook(setup func(*testing.T, *sandbox)) func(*testing.T, *sandbox) {
	return func(t *testing.T, sbx *sandbox) {
		t.Helper()

		setup(t, sbx)
		installHook(t, sbx, "repo/.git/hooks/post-index-change",
			fmt.Sprintf("#!/bin/sh\necho \"post-index-change $*\" >> %s/%s\n", sbx.root, indexHookLog))
	}
}

// withLockRemovingHook returns a setup that runs setup, then installs a
// post-index-change hook in "repo" that deletes the "locked" file of the admin
// directory of the worktree whose index changed. The index of the new worktree
// changes while "add" still holds its "initializing" lock, so the lock is gone
// before "add" releases it. Other repositories have no such file, so the hook
// does nothing for them.
func withLockRemovingHook(setup func(*testing.T, *sandbox)) func(*testing.T, *sandbox) {
	return func(t *testing.T, sbx *sandbox) {
		t.Helper()

		setup(t, sbx)
		installHook(t, sbx, "repo/.git/hooks/post-index-change",
			"#!/bin/sh\nrm -f \"$(git rev-parse --absolute-git-dir)/locked\"\n")
	}
}

// withConfigHook returns a setup that runs setup, then defines a post-index-change
// hook in the configuration, where git 2.54 and later reads it. An older git ignores
// the settings.
func withConfigHook(setup func(*testing.T, *sandbox)) func(*testing.T, *sandbox) {
	return withConfig(setup, "hook.idx.event", "post-index-change", "hook.idx.command", "true")
}

// withFsmonitorHook returns a setup that runs setup, then makes core.fsmonitor a
// hook that reports every path as changed. It needs no daemon, and has git write
// the fsmonitor extension and look at every file.
func withFsmonitorHook(setup func(*testing.T, *sandbox)) func(*testing.T, *sandbox) {
	return func(t *testing.T, sbx *sandbox) {
		t.Helper()

		setup(t, sbx)
		installHook(t, sbx, "fsmonitor.sh", "#!/bin/sh\nprintf 'token\\0/\\0'\n")
		sbx.git(t, "repo", "config", "core.fsmonitor", sbx.path("fsmonitor.sh"))
	}
}

// setupAttrsAtTarget is setupBasic with a .gitattributes file on "other" only: the
// source has none, so a clone of an unchanged *.txt file would hold LF where the
// target commit makes git write CRLF.
func setupAttrsAtTarget(t *testing.T, sbx *sandbox) {
	t.Helper()

	setupBasic(t, sbx)

	sbx.git(t, "repo", "checkout", "-q", "other")
	sbx.write(t, "repo/.gitattributes", "*.txt eol=crlf\n", perm644)
	commitAll(t, sbx, "attributes")
	sbx.git(t, "repo", "checkout", "-q", "main")
}

// attrTreeRef names a commit whose tree holds only a .gitattributes file with
// "*.txt text eol=crlf", for attr.tree and GIT_ATTR_SOURCE to point at.
const attrTreeRef = "refs/attrs/tree"

// setupAttrTree adds to setupBasic the commit that attrTreeRef names. The commit
// is no part of any branch, and no .gitattributes file is in the repository.
func setupAttrTree(t *testing.T, sbx *sandbox) {
	t.Helper()

	setupBasic(t, sbx)

	blob := strings.TrimSpace(sbx.gitInput(t, "repo", "*.txt text eol=crlf\n", "hash-object", "-w", "--stdin"))
	tree := strings.TrimSpace(sbx.gitInput(t, "repo", "100644 blob "+blob+"\t.gitattributes\n", "mktree"))
	commit := strings.TrimSpace(sbx.git(t, "repo", "commit-tree", tree, "-m", "attributes"))

	sbx.git(t, "repo", "update-ref", attrTreeRef, commit)
}

// attrSourceEnv points GIT_ATTR_SOURCE at attrTreeRef.
func attrSourceEnv(*sandbox) []string {
	return []string{"GIT_ATTR_SOURCE=" + attrTreeRef}
}
