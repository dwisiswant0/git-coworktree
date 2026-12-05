//go:build !windows

package main_test

import (
	"maps"
	"os"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// addScenario is a scenario for "add" that creates the worktree "w".
func addScenario(name string, setup func(*testing.T, *sandbox), args ...string) scenario {
	return newScenario(name, setup, append([]string{"add"}, args...)...).creating("w")
}

func gitDirEnv(sbx *sandbox) []string {
	return []string{"GIT_DIR=" + sbx.path("repo/.git")}
}

func altIndexEnv(sbx *sandbox) []string {
	return []string{"GIT_INDEX_FILE=" + sbx.path("alt-index")}
}

// TestAddParity runs "git worktree add" and "git coworktree add" on identical
// repositories and requires identical results, whether the command takes the
// copy-on-write path or passes through to git.
func TestAddParity(t *testing.T) {
	t.Parallel()

	groups := [][]scenario{
		branchScenarios(), fileScenarios(), lockScenarios(), hookScenarios(),
		errorScenarios(), placeScenarios(), sourceScenarios(), passthroughAddScenarios(), seedScenarios(),
		indexScenarios(),
	}

	for _, scen := range slices.Concat(groups...) {
		t.Run(scen.name, func(t *testing.T) {
			t.Parallel()
			compareScenario(t, scen)
		})
	}
}

func branchScenarios() []scenario {
	return []scenario{
		addScenario("implicit new branch", setupBasic, "../w").sharing(bigFile, "a.txt", "dir/b.txt", "bin/run.sh"),
		addScenario("new branch", setupBasic, "-b", "feature", "../w"),
		addScenario("new branch at another commit", setupBasic, "-b", "feature", "../w", "other"),
		addScenario("reset an existing branch", setupBasic, "-B", "other", "../w"),
		addScenario("check out an existing branch", setupBasic, "../w", "other"),
		addScenario("detach", setupBasic, "--detach", "../w"),
		addScenario("detach at another commit", setupBasic, "-d", "../w", "other").
			sharing(bigFile, "bin/run.sh").notSharing("a.txt"),
		addScenario("detach by revision", setupBasic, "../w", "other~1"),
		addScenario("force a checked-out branch", setupBasic, "-f", "../w", "main"),
		addScenario("force twice", setupBasic, "-ff", "../w"),
		addScenario("tracking branch from a remote", setupRemote, "--track", "-b", "feat", "../w", "origin/main"),
		addScenario("no-track", setupRemote, "--no-track", "-b", "feat", "../w", "origin/main"),
		addScenario("guess a remote branch from the path", setupRemote, "--guess-remote", "../remoteonly").
			creating("remoteonly"),
		addScenario("guess a remote branch from the commit-ish", setupRemote, "../w", "remoteonly"),
		addScenario("relative paths", setupBasic, "--relative-paths", "../w"),
		addScenario("no relative paths", setupBasic, "--no-relative-paths", "../w"),
	}
}

// fileScenarios cover which files a checkout writes: differing commits, and a
// source whose dirty state must not leak.
func fileScenarios() []scenario {
	return []scenario{
		addScenario("files, modes and types differ at another commit", setupBasic, "-d", "../w", "other"),
		addScenario("dirty source", setupDirty, "../w").
			sharing(bigFile, "bin/run.sh", "café/ünï.txt").notSharing("a.txt", "dir/b.txt"),
		addScenario("dirty source at another commit", setupDirty, "../w", "other"),
	}
}

func lockScenarios() []scenario {
	return []scenario{
		addScenario("quiet", setupBasic, "-q", "../w"),
		addScenario("quiet twice", setupBasic, "-qq", "-b", "feature", "../w"),
		addScenario("lock", setupBasic, "--lock", "../w"),
		addScenario("lock with a reason", setupBasic, "--lock", "--reason", "because", "../w"),
		addScenario("lock with an empty reason", setupBasic, "--lock", "--reason=", "../w"),
		addScenario("no-lock after lock", setupBasic, "--lock", "--no-lock", "../w"),
		addScenario("reason without lock", setupBasic, "--reason", "because", "../w"),

		// The lock is gone before add releases it. Git says nothing, goes on to the
		// post-checkout hook, and leaves nothing locked.
		addScenario("lock removed by a hook", withHook(withLockRemovingHook(setupBasic), 0), "../w"),
		addScenario("lock removed by a hook, failing post-checkout", withHook(withLockRemovingHook(setupBasic), 3), "../w"),
	}
}

func hookScenarios() []scenario {
	hooked := withHook(setupBasic, 0)

	return []scenario{
		addScenario("succeeding hook", hooked, "../w"),
		addScenario("failing hook", withHook(setupBasic, 3), "../w"),
		addScenario("hook with -q", hooked, "-q", "../w"),
		addScenario("hook with a detached HEAD", hooked, "-d", "../w", "other"),
		addScenario("hook from a subdirectory", hooked, "../../w").in("repo/dir"),

		// A relative core.hooksPath belongs to the repository the command runs in,
		// not to the new worktree.
		addScenario("relative hooksPath to an ignored directory", setupHusky, "../w"),
		addScenario("relative hooksPath to an ignored directory, from a subdirectory", setupHusky, "../../w").
			in("repo/dir"),
		addScenario("relative hooksPath given with -c", setupHuskyDir, "../w").withPre("-c", "core.hooksPath=.husky/_"),
		addScenario("relative hooksPath to a directory the target commit changes", setupTrackedHooks,
			"../w", "other"),
		addScenario("relative hooksPath to a changed directory, new branch", setupTrackedHooks,
			"-b", "nb", "../w", "other"),
	}
}

// errorScenarios fail in git's own checks, before or while creating the worktree.
func errorScenarios() []scenario {
	return []scenario{
		addScenario("branch checked out elsewhere", setupBasic, "../w", "main"),
		addScenario("invalid reference", setupBasic, "../w", "nonexistent"),
		addScenario("branch already exists", setupBasic, "-b", "other", "../w"),
		addScenario("path already exists", setupBasic, "../repo"),
		addScenario("track without a new branch", setupBasic, "--track", "../w", "other"),
		addScenario("conflicting -b and -d", setupBasic, "-b", "x", "--detach", "../w"),
		addScenario("no path", setupBasic, "-b", "x"),
		addScenario("too many arguments", setupBasic, "../w", "main", "extra"),
		// Seeding stops with a warning in these: the filter is required and has no
		// clean command, and a.txt's stat data are stale, so "git ls-files -m" has to
		// hash a.txt through the filter in the source and fails.
		addScenario("failing checkout removes the worktree", withStaleStat(setupBadFilter), "../w").
			withPre(badFilter()...).warnsOfSeeding(),
		addScenario("failing checkout keeps the branch", withStaleStat(setupBadFilter), "-b", "kept", "../w").
			withPre(badFilter()...).warnsOfSeeding(),
		addScenario("failing checkout through a symlinked path", withStaleStat(setupSymlinkTarget), "../lnk").
			creating("lnk").withPre(badFilter()...).warnsOfSeeding(),
	}
}

// badFilter makes the smudge filter that setupBadFilter's attributes name fail.
func badFilter() []string {
	return []string{"-c", "filter.bad.smudge=false", "-c", "filter.bad.required=true"}
}

// sourceScenarios vary what the new worktree is added from.
func sourceScenarios() []scenario {
	return []scenario{
		addScenario("sparse-checkout source", setupSparse, "../w").withoutSharing(),
		addScenario("source with a submodule", setupSubmodule, "../w"),
		newScenario("from a linked worktree", setupLinked, "add", "../x").creating("x").in("w"),
		newScenario("from a subdirectory of a linked worktree", setupLinked, "add", "../../x").
			creating("x").in("w/dir"),
	}
}

// placeScenarios vary where and how the command runs.
func placeScenarios() []scenario {
	return []scenario{
		newScenario("bare repository", setupBare, "add", "../new").creating("new").in("bare").onRepo("bare"),
		newScenario("bare repository, new branch", setupBare, "add", "-b", "nb", "../new", "other").
			creating("new").in("bare").onRepo("bare"),
		newScenario("nested in the source", setupBasic, "add", "wt/nested").creating("repo/wt/nested"),
		addScenario("from a subdirectory", setupBasic, "../../w").in("repo/dir"),
		addScenario("with -C", setupBasic, "../w").in(".").withPre("-C", "repo"),
		addScenario("with -c", setupBasic, "../w").withPre("-c", "core.abbrev=12"),
		addScenario("with GIT_DIR", setupBasic, "../w").withEnv(gitDirEnv),
		addScenario("space in the path", setupBasic, "-b", "spaced", "../my wt").creating("my wt"),
		addScenario("unicode in the path", setupBasic, "-b", "unicode", "../\u00fcn\u00ef").creating("\u00fcn\u00ef"),
		addScenario("newline in the path", setupBasic, "-b", "newline", "../a\nb").creating("a\nb"),
	}
}

// seedScenarios are the cases in which seeding must leave a file to git, or
// not seed at all, so that the new worktree is what native git writes: each
// property of the source that a clone would carry over or that conversion
// changes, and the states of the source that the clone must not reflect.
func seedScenarios() []scenario {
	crlf := withAttributes("*.txt eol=crlf", nil)
	// The files of setupDirs that keep their clone in either recording path, and
	// those that git writes, because the source isn't what checkout creates.
	dirsShared := []string{
		bigFile, "pure/a.txt", "pure/sub/b.txt", "pure/sub/deep/c.txt", "untracked/t.txt", "linked/l.txt",
		"mixed/clean/y.txt", "attrfile/plain.txt", "a.txt",
	}
	dirsUnshared := []string{"modefile/f.txt", "edited/e.txt"}

	if runtime.GOOS == "linux" {
		// A clone on Linux copies no extended attributes, so x.txt keeps its
		// clone, and comparing it with native's catches a clone that carries
		// one: nothing checks the clones before git's refresh on Linux.
		dirsShared = append(dirsShared, "attrfile/x.txt")
	} else {
		dirsUnshared = append(dirsUnshared, "attrfile/x.txt", "lockedfile/f.txt")
	}

	return []scenario{
		// The group-writable file is the one whose metadata no platform lets a clone
		// carry; the others differ only on some platforms.
		addScenario("source metadata that differs from git's", setupMetadata, "../w").
			sharing(bigFile, "meta/plain.txt", "private/inside.txt", "a.txt").notSharing("meta/group.txt"),
		addScenario("source metadata at another commit", setupMetadata, "-d", "../w", "other"),
		addScenario("directories that a whole clone would spoil", setupDirs, "../w").
			sharing(dirsShared...).notSharing(dirsUnshared...),
		// Git's refresh records a clone without looking at its extended attributes.
		addScenario("directories that a whole clone would spoil, recorded by git's refresh", setupDirs, "../w").
			withPre("-c", "coworktree.patchIndex=false").sharing(dirsShared...).notSharing(dirsUnshared...),
		addScenario("directories at another commit", setupDirs, "-d", "../w", "other"),
		addScenario("assume-unchanged and skip-worktree entries", setupHidden, "../w").
			sharing(bigFile, "bin/run.sh").notSharing("a.txt"),
		addScenario("text=auto", withAttributes("* text=auto", nil), "../w").sharing(bigFile, "a.txt", "bin/run.sh"),
		addScenario("a CRLF file in the source", setupCRLFSource, "../w").sharing(bigFile, "a.txt").notSharing("crlf.txt"),
		addScenario("eol=crlf", crlf, "../w").sharing(bigFile, "bin/run.sh").notSharing("a.txt", "dir/b.txt"),
		addScenario("eol=crlf at another commit", crlf, "-d", "../w", "other"),
		addScenario("core.autocrlf=true", setupBasic, "../w").withPre("-c", "core.autocrlf=true").
			withoutSharing(),
		addScenario("core.autocrlf=input", setupBasic, "../w").withPre("-c", "core.autocrlf=input").sharing(bigFile, "a.txt"),
		addScenario("core.autocrlf=true with a CRLF checkout", setupCRLFCheckout, "../w").
			withPre("-c", "core.autocrlf=true").
			sharing(crlfBigFile, "a.txt", "dir/b.txt", "bin/run.sh").notSharing(bigFile),
		addScenario("core.autocrlf=true with a CRLF checkout at another commit", setupCRLFCheckout, "-d", "../w", "other").
			withPre("-c", "core.autocrlf=true"),
		addScenario("core.autocrlf=true with a CRLF checkout, without the patch", setupCRLFCheckout, "../w").
			withPre("-c", "core.autocrlf=true", "-c", patchIndexOff).withoutSharing(),
		addScenario("core.eol=crlf", setupBasic, "../w").withPre("-c", "core.eol=crlf").
			sharing(bigFile, "a.txt", "dir/b.txt", "bin/run.sh"),
		addScenario("core.eol=crlf with text=auto", withAttributes("* text=auto", nil), "../w").
			withPre("-c", "core.eol=crlf").withoutSharing(),
		// Checkout reads attributes from this tree before the index; check-attr
		// --cached would read the index only.
		addScenario("attr.tree", setupAttrTree, "../w").withPre("-c", "attr.tree="+attrTreeRef).
			sharing(bigFile, "bin/run.sh").notSharing("a.txt"),
		addScenario("GIT_ATTR_SOURCE", setupAttrTree, "../w").withEnv(attrSourceEnv).
			sharing(bigFile, "bin/run.sh").notSharing("a.txt"),
		addScenario("ident", setupIdent, "../w").sharing(bigFile, "a.txt").notSharing("stamp.id"),
		addScenario("a filter from -c", setupFilter, "../w").withPre(filterConfig()...).
			sharing(bigFile, "a.txt").notSharing("hello.f"),
		// Native marks every entry that checkout writes assume-unchanged.
		addScenario("core.ignoreStat", withIgnoreStat(setupBasic), "../w").sharing(bigFile, "a.txt", "bin/run.sh"),
		addScenario("core.ignoreStat at another commit", withIgnoreStat(setupBasic), "-d", "../w", "other").
			sharing(bigFile, "bin/run.sh").notSharing("a.txt"),
		addScenario("core.ignoreStat with a CRLF file in the source", withIgnoreStat(setupCRLFSource), "../w").
			sharing(bigFile, "a.txt").notSharing("crlf.txt"),
		addScenario("core.ignoreStat with a gitlink", withIgnoreStat(setupGitlink), "../w").
			sharing(bigFile, "a.txt", "bin/run.sh"),
		addScenario("symlinks and a gitlink", setupGitlink, "../w").sharing(bigFile, "a.txt", "bin/run.sh"),
		addScenario("case-only name pairs", setupCasePairs, "../w").unchecked().sharing(bigFile, "a.txt", "pairs/other.txt"),
		addScenario("target on another filesystem", withXdev(setupBasic), "../xdev/w").creating("xdev/w").withoutSharing(),
	}
}

// indexScenarios vary what the index of the new worktree is like: how git writes
// it, which git settings change how it compares files, and which tell the patch of
// the index to give way to git's refresh. Each must end in the files, index and
// status that native git leaves, with the same blocks shared.
func indexScenarios() []scenario {
	shared := []string{bigFile, "a.txt", "dir/b.txt", "bin/run.sh"}

	return []scenario{
		addScenario("index.version=4", withConfig(setupBasic, "index.version", "4"), "../w").sharing(shared...),
		addScenario("index.version=4 at another commit", withConfig(setupBasic, "index.version", "4"), "-d", "../w", "other").
			sharing(bigFile, "bin/run.sh").notSharing("a.txt"),
		addScenario("feature.manyFiles", withConfig(setupBasic, "feature.manyFiles", "true"), "../w").sharing(shared...),
		addScenario("index.skipHash", withConfig(setupBasic, "index.skipHash", "true"), "../w").sharing(shared...),
		addScenario("index.skipHash and index.version=4",
			withConfig(setupBasic, "index.skipHash", "true", "index.version", "4"), "../w").sharing(shared...),
		addScenario("core.untrackedCache", withConfig(setupBasic, "core.untrackedCache", "true"), "../w").sharing(shared...),
		// Git's read-tree doesn't write a split index, so this one takes the patch.
		addScenario("core.splitIndex", withConfig(setupBasic, "core.splitIndex", "true"), "../w").sharing(shared...),
		addScenario("core.checkStat=minimal", withConfig(setupBasic, "core.checkStat", "minimal"), "../w").sharing(shared...),
		addScenario("core.trustctime=false", withConfig(setupBasic, "core.trustctime", "false"), "../w").sharing(shared...),
		addScenario("fsmonitor hook", withFsmonitorHook(setupBasic), "../w").sharing(shared...),
		addScenario("post-index-change hook", withIndexHook(setupBasic), "../w").sharing(shared...),
		addScenario("post-index-change hook defined in the configuration", withConfigHook(setupBasic), "../w").
			sharing(shared...),
		addScenario("post-index-change hook at another commit", withIndexHook(setupBasic), "-d", "../w", "other").
			sharing(bigFile, "bin/run.sh").notSharing("a.txt"),
		addScenario("SHA-256 repository", setupSHA256, "../w").sharing(shared...),
		addScenario("SHA-256 repository at another commit", setupSHA256, "-d", "../w", "other").
			sharing(bigFile, "bin/run.sh").notSharing("a.txt"),
		addScenario("SHA-256 repository, index.version=4 and index.skipHash",
			withConfig(setupSHA256, "index.version", "4", "index.skipHash", "true"), "../w").sharing(shared...),
		addScenario("attributes only at the target commit", setupAttrsAtTarget, "-d", "../w", "other").
			sharing(bigFile, "bin/run.sh").notSharing("café/ünï.txt"),
		addScenario("coworktree.patchIndex=false", setupBasic, "../w").withPre("-c", "coworktree.patchIndex=false").
			sharing(shared...),
		// The patch marks the entries it records assume-valid, as checkout does, and
		// the refresh that the kill switch brings back keeps the mark (--really-refresh).
		addScenario("core.ignoreStat and index.version=4", withIgnoreStat(withConfig(setupBasic, "index.version", "4")),
			"../w").sharing(shared...),
		addScenario("core.ignoreStat and coworktree.patchIndex=false", withIgnoreStat(setupBasic), "../w").
			withPre("-c", "coworktree.patchIndex=false").sharing(shared...),
	}
}

// withXdev returns a setup that runs setup, then links "xdev" to a directory on
// another file system.
func withXdev(setup func(*testing.T, *sandbox)) func(*testing.T, *sandbox) {
	return func(t *testing.T, sbx *sandbox) {
		t.Helper()

		sbx.linkXdev(t)
		setup(t, sbx)
	}
}

// TestStaleStatForcesHashing checks what the failing-checkout scenarios rely on:
// after withStaleStat, "git ls-files -m" has to hash a.txt through its filter, so
// it fails with the filter that setupBadFilter's attributes name. Git compares
// times at one-second granularity, so a rewrite of the file would not do it
// when the index was written in the same second.
func TestStaleStatForcesHashing(t *testing.T) {
	t.Parallel()

	sbx := newSandbox(t, "A")
	withStaleStat(setupBadFilter)(t, sbx)

	args := append(badFilter(), "ls-files", "-m")
	got := execIn(t, sbx.path(repoDir), sbx.env, "git", args...)

	if got.code == 0 {
		t.Errorf("ls-files -m succeeded: it didn't hash a.txt through the failing filter\n%s", got.stderr)
	}
}

// passthroughAddScenarios are commands that git handles itself: the environment
// moves the index, or an option means something the checkout path doesn't do.
func passthroughAddScenarios() []scenario {
	return []scenario{
		addScenario("GIT_INDEX_FILE set", setupBasic, "../w").withEnv(altIndexEnv).unchecked(),
		addScenario("empty repository infers --orphan", setupEmpty, "../w").unchecked(),
		addScenario("empty repository with -b", setupEmpty, "-b", "newbranch", "../w").unchecked(),
		addScenario("--orphan", setupBasic, "--orphan", "../w").unchecked(),
		addScenario("--no-checkout", setupBasic, "--no-checkout", "../w").unchecked(),
		addScenario("--no-checkout then --checkout", setupBasic, "--no-checkout", "--checkout", "../w"),
		addScenario("help", setupBasic, "--help").unchecked(),
		addScenario("-h", setupBasic, "-h").unchecked(),
		addScenario("abbreviated option", setupBasic, "--det", "../w").unchecked(),
		addScenario("--end-of-options", setupBasic, "--end-of-options", "../w").unchecked(),
		addScenario("unknown option", setupBasic, "--frobnicate", "../w").unchecked(),
		addScenario("branch name that starts with equals", setupBasic, "-b=foo", "../w"),
		addScenario("equals in a short cluster", setupBasic, "-qb=foo", "../w"),
		addScenario("go test cluster", setupBasic, "-test.x", "../w").unchecked(),
		addScenario("value for a boolean option", setupBasic, "--detach=true", "../w").unchecked(),
		addScenario("value for a counted option", setupBasic, "--force=2", "../w").unchecked(),
		addScenario("value for a negation that clears a value", setupBasic, "--lock", "--no-reason=foo", "../w").unchecked(),
		addScenario("track with a mode", setupRemote, "--track=direct", "-b", "feat", "../w", "origin/main"),
	}
}

// TestHookEnvironment documents how the post-checkout hook's environment
// differs from native git, because "git hook run" supplies it. Git's own hook
// run unsets GIT_DIR and GIT_WORK_TREE; "git hook run" exports GIT_DIR, which
// points at the new worktree's admin directory, and GIT_PREFIX comes from the
// directory it runs in rather than the user's.
func TestHookEnvironment(t *testing.T) {
	t.Parallel()

	for _, tcase := range hookEnvCases() {
		t.Run(tcase.name, func(t *testing.T) {
			t.Parallel()

			scen := addScenario("hook", tcase.setup, tcase.path).in(tcase.cwd).withEnv(tcase.env).withPre(tcase.pre...)
			nativeBox, oursBox := newSandbox(t, "A"), newSandbox(t, "B")

			for _, box := range []*sandbox{nativeBox, oursBox} {
				scen.setup(t, box)
			}

			if got := scen.run(t, nativeBox, "worktree"); got.code != 0 {
				t.Fatalf("native add failed: %+v", got)
			}

			if got := scen.run(t, oursBox, "coworktree"); got.code != 0 {
				t.Fatalf("coworktree add failed: %+v", got)
			}

			assertHookEnv(t, hookEnv(t, nativeBox), hookEnv(t, oursBox), hookWant{
				prefix:   tcase.prefix,
				adminDir: oursBox.path("repo/.git/worktrees/w"),
				hooksDir: oursBox.path("repo/.husky/_"),
				hooks:    tcase.hooks,
			})
		})
	}
}

// hookEnvCase is one command line for TestHookEnvironment. hooks says how
// GIT_CONFIG_PARAMETERS differs; see assertHookEnv.
type hookEnvCase struct {
	name   string
	setup  func(*testing.T, *sandbox)
	cwd    string
	path   string
	pre    []string
	env    func(sbx *sandbox) []string
	prefix string
	hooks  hooksPathKind
}

func hookEnvCases() []hookEnvCase {
	hooked := withHook(setupBasic, 0)
	flag := []string{"-c", "core.hooksPath=.husky/_"}

	return []hookEnvCase{
		{name: "from the top level", setup: hooked, cwd: repoDir, path: pathW, pre: nil, env: nil,
			prefix: "", hooks: hooksPathUnset},
		{name: "from a subdirectory", setup: hooked, cwd: "repo/dir", path: "../../w", pre: nil, env: nil,
			prefix: "dir/", hooks: hooksPathUnset},
		// The user's GIT_DIR must not reach the hook.
		{name: "with GIT_DIR", setup: hooked, cwd: repoDir, path: pathW, pre: nil, env: gitDirEnv,
			prefix: "", hooks: hooksPathUnset},
		{name: "relative core.hooksPath from config", setup: setupHusky, cwd: repoDir, path: pathW, pre: nil,
			env: nil, prefix: "", hooks: hooksPathFromConfig},
		{name: "relative core.hooksPath from -c", setup: setupHuskyDir, cwd: repoDir, path: pathW, pre: flag,
			env: nil, prefix: "", hooks: hooksPathFromFlag},
	}
}

// pathW is where most scenarios add their worktree, from the repository.
const pathW = "../w"

// hooksPathKind is how a relative core.hooksPath reaches the repository.
type hooksPathKind int

const (
	// hooksPathUnset: core.hooksPath is unset or absolute, and the hook
	// environments match.
	hooksPathUnset hooksPathKind = iota
	// hooksPathFromConfig: set in the repository's config, so only coworktree
	// has GIT_CONFIG_PARAMETERS, where it passes the absolute path of the
	// invoking repository's hooks to "git hook run".
	hooksPathFromConfig
	// hooksPathFromFlag: set with "git -c", so both have GIT_CONFIG_PARAMETERS
	// and coworktree appends the absolute path.
	hooksPathFromFlag
)

// hookWant is what assertHookEnv expects.
type hookWant struct {
	prefix   string
	adminDir string
	hooksDir string
	hooks    hooksPathKind
}

// assertHookEnv checks the documented differences between the hook environment
// of native git and of coworktree, and that nothing else differs.
func assertHookEnv(t *testing.T, native, ours map[string]string, want hookWant) {
	t.Helper()

	if dir, ok := native["GIT_DIR"]; ok {
		t.Errorf("native hook has GIT_DIR=%s, want it unset", dir)
	}

	if ours["GIT_DIR"] != want.adminDir {
		t.Errorf("coworktree hook GIT_DIR = %q, want %q", ours["GIT_DIR"], want.adminDir)
	}

	if native["GIT_PREFIX"] != want.prefix || ours["GIT_PREFIX"] != "" {
		t.Errorf("GIT_PREFIX: native %q, want %q; coworktree %q, want empty",
			native["GIT_PREFIX"], want.prefix, ours["GIT_PREFIX"])
	}

	assertHooksParameters(t, native["GIT_CONFIG_PARAMETERS"], ours["GIT_CONFIG_PARAMETERS"], want)

	for _, env := range []map[string]string{native, ours} {
		delete(env, "GIT_DIR")
		delete(env, "GIT_PREFIX")
		delete(env, "GIT_CONFIG_PARAMETERS")
	}

	if !maps.Equal(native, ours) {
		t.Errorf("other hook variables differ: native %v, coworktree %v", native, ours)
	}
}

// assertHooksParameters checks GIT_CONFIG_PARAMETERS. coworktree runs the hook
// through "git -c core.hooksPath=<absolute> hook run" when a relative hooksPath
// would point somewhere else in the new worktree, so it gains that setting.
func assertHooksParameters(t *testing.T, native, ours string, want hookWant) {
	t.Helper()

	added := "'core.hooksPath'='" + want.hooksDir + "'"

	switch want.hooks {
	case hooksPathUnset:
		if native != ours {
			t.Errorf("GIT_CONFIG_PARAMETERS: native %q, coworktree %q; want equal", native, ours)
		}
	case hooksPathFromConfig:
		if native != "" || ours != added {
			t.Errorf("GIT_CONFIG_PARAMETERS: native %q, want empty; coworktree %q, want %q", native, ours, added)
		}
	case hooksPathFromFlag:
		given := "'core.hooksPath'='.husky/_'"
		if native != given || ours != given+" "+added {
			t.Errorf("GIT_CONFIG_PARAMETERS: native %q, want %q; coworktree %q, want %q",
				native, given, ours, given+" "+added)
		}
	}
}

// hookEnv returns the GIT_ variables that the hook in sbx recorded.
func hookEnv(t *testing.T, sbx *sandbox) map[string]string {
	t.Helper()

	data, err := os.ReadFile(sbx.path("hook-env.log"))
	if err != nil {
		t.Fatal(err)
	}

	env := map[string]string{}

	for line := range strings.Lines(string(data)) {
		key, value, _ := strings.Cut(strings.TrimSuffix(line, "\n"), "=")
		env[key] = value
	}

	return env
}
