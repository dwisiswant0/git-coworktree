package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/spf13/pflag" //nolint:depguard // pflag is a declared dependency; it parses the options of "worktree add".

	"go.dw1.io/git-coworktree/internal/reflink" //nolint:depguard // the module's own clone primitive; depguard's default list denies every non-stdlib import.
)

// The options of "git worktree add" are modelled in pflag, which parses a
// different language than git's parse-options. Every option value is a type
// that accepts only what git accepts: an option without a value takes one of
// two sentinels that contain a NUL byte, which no argument can contain, so
// "--detach=true" or "--force=2" fail to parse instead of being accepted.
// Anything pflag cannot parse, and every form it would read differently from
// git, is left to "git worktree add" itself (see parseAdd).
const (
	flagOn  = "\x00on"  // value of an option given as "--name"
	flagOff = "\x00off" // value of an option given as "--no-name"
)

var errTakesNoValue = errors.New("option takes no value")

// toggle is a boolean option. It records whether it was given and what its last
// occurrence said, so "--lock --no-lock" and "--no-lock --lock" differ.
type toggle struct {
	set bool
	on  bool
}

func (t *toggle) Set(value string) error {
	switch value {
	case flagOn:
		t.on = true
	case flagOff:
		t.on = false
	default:
		return errTakesNoValue
	}

	t.set = true

	return nil
}

func (t *toggle) String() string { return strconv.FormatBool(t.on) }

func (*toggle) Type() string { return "toggle" }

// enabled reports whether the last occurrence turned the option on.
func (t *toggle) enabled() bool { return t.set && t.on }

// counter is a repeatable option, such as "-ff". "--no-name" resets it.
type counter struct {
	n int
}

func (c *counter) Set(value string) error {
	switch value {
	case flagOn:
		c.n++
	case flagOff:
		c.n = 0
	default:
		return errTakesNoValue
	}

	return nil
}

func (c *counter) String() string { return strconv.Itoa(c.n) }

func (*counter) Type() string { return "counter" }

// text is an option with a value. "--no-name", where git has one, clears it.
type text struct {
	val string
	set bool
}

func (t *text) Set(value string) error {
	if value == flagOff {
		t.val, t.set = "", false

		return nil
	}

	t.val, t.set = value, true

	return nil
}

func (t *text) String() string { return t.val }

func (*text) Type() string { return "string" }

// clearer is the "--no-name" form of an option with a value: it clears the
// option, and takes no value of its own, as in git ("--no-reason=x" is an
// error there).
type clearer struct {
	target *text
}

func (c clearer) Set(value string) error {
	if value != flagOff {
		return errTakesNoValue
	}

	return c.target.Set(flagOff)
}

func (clearer) String() string { return "" }

func (clearer) Type() string { return "string" }

// addOpts holds the options of one "git worktree add" command line.
type addOpts struct {
	force, quiet                      counter
	newBranch, resetBranch, reason    text
	detach, orphan, checkout, lock    toggle
	track, guessRemote, relativePaths toggle
	help                              toggle
	paths                             []string
	// clone is what seeding clones files with, and remove what deletes a
	// worktree that could not be populated. Tests replace them.
	clone  cloneFunc
	remove removeFunc
}

// removeFunc is the type of removeWorktree.
type removeFunc func(runner git, path string, throughLink bool)

// flags registers the options of "git worktree add" (builtin/worktree.c:790-812)
// with the negations git accepts.
func (o *addOpts) flags() *pflag.FlagSet {
	flagSet := pflag.NewFlagSet("add", pflag.ContinueOnError)
	flagSet.SetOutput(io.Discard)

	negatable(flagSet, &o.force, "force", "f")
	negatable(flagSet, &o.quiet, "quiet", "q")
	negatable(flagSet, &o.detach, "detach", "d")
	negatable(flagSet, &o.orphan, "orphan", "")
	negatable(flagSet, &o.checkout, "checkout", "")
	negatable(flagSet, &o.lock, "lock", "")
	negatable(flagSet, &o.track, "track", "")
	negatable(flagSet, &o.guessRemote, "guess-remote", "")
	negatable(flagSet, &o.relativePaths, "relative-paths", "")

	// -b and -B have no long form in git, and pflag needs one. These names
	// contain a NUL byte, so no argument can spell them and no argument can
	// reach the options through a long name by accident. A pass-through check
	// for "the synthetic name appeared in argv" would therefore never fire.
	flagSet.VarP(&o.newBranch, "\x00b", "b", "")
	flagSet.VarP(&o.resetBranch, "\x00B", "B", "")

	flagSet.Var(&o.reason, "reason", "")

	flagSet.VarPF(clearer{target: &o.reason}, "no-reason", "", "").NoOptDefVal = flagOff

	// pflag prints usage for -h and --help unless they are defined.
	flagSet.VarPF(&o.help, "help", "h", "").NoOptDefVal = flagOn

	return flagSet
}

// negatable registers "--name" and "--no-name" for one shared value. A short
// name is optional.
func negatable(flagSet *pflag.FlagSet, value pflag.Value, name, short string) {
	flagSet.VarPF(value, name, short, "").NoOptDefVal = flagOn
	flagSet.VarPF(value, "no-"+name, "", "").NoOptDefVal = flagOff
}

// misparsed reports whether pflag would read arg differently from git, or
// ignore it.
//
//   - git hands the rest of a short option cluster to the option verbatim, so
//     "-b=foo" names the branch "=foo"; pflag drops the "=".
//   - pflag silently skips a short cluster that starts with "test." (a go test
//     convenience), where git rejects it.
//
// Both only matter in an argument that starts with a single dash. A path that
// happens to look like one is merely left to git.
func misparsed(arg string) bool {
	if len(arg) < 2 || arg[0] != '-' || arg[1] == '-' {
		return false
	}

	return strings.Contains(arg, "=") || strings.Contains(arg, "test.")
}

// parseAdd parses the arguments after "git worktree add". It returns false
// when "git worktree add" must handle them unchanged: when they don't parse,
// ask for help, or mean something the copy-on-write path doesn't implement.
func parseAdd(args []string) (*addOpts, bool) {
	if slices.ContainsFunc(args, misparsed) {
		return nil, false
	}

	var opts addOpts

	opts.clone = reflink.CloneFile
	opts.remove = removeWorktree

	flagSet := opts.flags()

	err := flagSet.Parse(args)
	if err != nil || opts.help.enabled() {
		return nil, false
	}

	opts.paths = flagSet.Args()

	switch {
	case len(opts.paths) < 1 || len(opts.paths) > 2:
		return nil, false
	case opts.orphan.enabled(), opts.checkout.set && !opts.checkout.on:
		// Git skips the checkout for these, so add has nothing to do.
		return nil, false
	case opts.reason.set && !opts.lock.enabled():
		// Git dies with "--reason requires --lock". Adding the "initializing"
		// lock would hide that.
		return nil, false
	}

	return &opts, true
}

// rebuild returns the user's options as arguments for "git worktree add",
// without --checkout, which the caller controls. Options the user didn't give
// are left out, so git's defaults and config still apply. --lock and --reason
// are included only if the user gave a lock; see ownsLock.
func (o *addOpts) rebuild() []string {
	var args []string

	for range o.force.n {
		args = append(args, "--force")
	}

	for range o.quiet.n {
		args = append(args, "--quiet")
	}

	if o.newBranch.set {
		args = append(args, "-b", o.newBranch.val)
	}

	if o.resetBranch.set {
		args = append(args, "-B", o.resetBranch.val)
	}

	if o.detach.enabled() {
		args = append(args, "--detach")
	}

	if o.lock.enabled() {
		args = append(args, "--lock")

		if o.reason.set {
			args = append(args, "--reason", o.reason.val)
		}
	}

	return append(args, o.rebuildTristate()...)
}

// rebuildTristate returns the options whose default comes from git config,
// in the form the user last gave them. A form the user didn't give stays out,
// so that the config applies.
func (o *addOpts) rebuildTristate() []string {
	var args []string

	for _, opt := range []struct {
		name string
		val  *toggle
	}{
		{name: "track", val: &o.track},
		{name: "guess-remote", val: &o.guessRemote},
		{name: "relative-paths", val: &o.relativePaths},
	} {
		switch {
		case opt.val.enabled():
			args = append(args, "--"+opt.name)
		case opt.val.set:
			args = append(args, "--no-"+opt.name)
		}
	}

	return args
}

// ownsLock reports whether add locks the new worktree while it populates it,
// because the user didn't ask for a lock. Git does the same ("initializing")
// so that "git worktree prune" leaves a half-built worktree alone.
func (o *addOpts) ownsLock() bool { return !o.lock.enabled() }

// minGit is the oldest git with "git hook run --ignore-missing".
const (
	minGitMajor = 2
	minGitMinor = 36
)

// needsGit reports whether the environment requires "git worktree add" to
// handle the command itself.
func (o *addOpts) needsGit(runner git) bool {
	// Without a clone primitive the seeding step could never clone anything.
	if !reflink.Supported {
		return true
	}

	// Git's reset child inherits GIT_INDEX_FILE, so a native add writes the new
	// worktree's index to that file. The copy-on-write path never sees it.
	_, ok := os.LookupEnv("GIT_INDEX_FILE")
	if ok {
		return true
	}

	out, err := runner.query(context.Background(), "version")
	if err != nil || !atLeast(string(out), minGitMajor, minGitMinor) {
		return true
	}

	// Without a commit-ish and without a valid HEAD, git infers --orphan
	// (dwim_orphan in builtin/worktree.c), and that rejects --no-checkout.
	if len(o.paths) == 1 {
		_, err = runner.query(context.Background(), "rev-parse", "--verify", "--quiet", "HEAD^{commit}")

		return err != nil
	}

	return false
}

// atLeast reports whether the output of "git version" names a version of at
// least major.minor.
func atLeast(versionOutput string, major, minor int) bool {
	var gotMajor, gotMinor int

	_, err := fmt.Sscanf(versionOutput, "git version %d.%d", &gotMajor, &gotMinor)

	return err == nil && (gotMajor > major || gotMajor == major && gotMinor >= minor)
}

// runAdd runs "git coworktree add".
func runAdd(runner git, args []string, umask os.FileMode) error {
	opts, ok := parseAdd(args)
	if !ok || opts.needsGit(runner) {
		return execWorktree(runner, append([]string{subAdd}, args...))
	}

	return opts.create(runner, umask)
}

// create adds the worktree the way "git worktree add" does: git creates it
// without a checkout, seeding clones what it can, and the same "git reset
// --hard" that git runs itself writes the rest. The ignored files that the
// source's .worktreeinclude lists come last, before the hook.
func (o *addOpts) create(runner git, umask os.FileMode) error {
	toplevel := topLevel(runner)

	// The signals are caught before anything is made, as git catches them before
	// it makes its own junk (builtin/worktree.c:483-488). The first one doesn't
	// reach the git that adds the worktree, even if it arrives before git starts,
	// so that git's exit status says whether it made the worktree: 0 means it did.
	// Any other status means that it made nothing or removed its own junk, so add
	// removes nothing. A repeated signal does reach that git, because a git that
	// hangs, in a hook for example, must be stoppable, and git removes its own
	// junk on it. One exception: a signal that kills git after it made the
	// worktree and before it exited, whether add forwarded it or it went to the
	// whole process group, leaves the worktree empty and locked as
	// "initializing", as a SIGKILL does. That is litter, not data loss.
	ctx, repeated, disarm, release := armCleanupSignals()
	guard := signalGuard{disarm: disarm, release: release}

	// The first signal cancels the listing of the source but not the add: the
	// listing only reads, and it is stopped before anything is removed.
	listing := listSourceEarly(ctx, runner, toplevel)

	err := o.runAdd(repeated, runner)
	if err != nil {
		listing.stop()

		// Git made nothing, removed its junk, or left the empty locked worktree
		// described above. None of it is add's to remove. If a signal arrived, add
		// ends by it as git would.
		return guard.end(err, nil)
	}

	created, list, err := o.locate(ctx, runner)
	if err != nil || ctx.Err() != nil {
		listing.stop()

		return guard.end(err, func() { o.removeRegistered(runner) })
	}

	var seed *seeder

	src, hasSource := selectSource(runner, toplevel, list, created)
	if hasSource {
		seed = newSeeder(src, runner.inWorktree(created.path), umask, o.clone)
		seed.listing = listing
	}

	oid, err := o.populateGuarded(ctx, guard, runner, created.path, seed)
	if err != nil {
		return err
	}

	ctx = context.Background()

	if o.ownsLock() {
		unlockNew(ctx, runner, created.path)
	}

	// The signal handler is off by now, so a signal here leaves the worktree, as
	// one during the hook does. The hook runs after the includes, so that it can
	// use the ignored files.
	if hasSource {
		includeAfterAdd(newIncluder(src, runner.inWorktree(created.path), list))
	}

	// A failing hook sets the exit status but keeps the worktree, as in git
	// (builtin/worktree.c:572-588). The null OID is as long as the real one.
	null := strings.Repeat("0", len(oid))
	hookArgs := []string{"hook", "run", "--ignore-missing", "post-checkout", "--", null, oid, "1"}

	hooks := runner.forHook(created.path)

	dir, differs := hooksDirOverride(ctx, runner, hooks)
	if differs {
		hookArgs = append([]string{"-c", "core.hooksPath=" + dir}, hookArgs...)
	}

	return hooks.run(ctx, hookArgs...)
}

// unlockNew removes the "initializing" lock of the worktree at path. Like git
// (builtin/worktree.c:565-570), it goes on when it can't: a hook can delete the
// lock file before this runs, which git ignores silently, and any other failure
// is a warning. Neither changes the exit status.
func unlockNew(ctx context.Context, runner git, path string) {
	_, unlockErr := runner.query(ctx, cmdWorktree, "unlock", path)
	if unlockErr == nil {
		return
	}

	admin, err := adminDir(ctx, runner.inWorktree(path))
	if err == nil {
		_, err = os.Lstat(filepath.Join(admin, "locked"))
		if errors.Is(err, fs.ErrNotExist) {
			return
		}
	}

	fmt.Fprintln(os.Stderr, "warning: could not unlock the new worktree:", unlockErr)
}

// hooksDirOverride reports the hooks directory of the repository the command
// runs in, when "git hook run" in the new worktree would look somewhere else.
// Git finds the hook before it runs it in the new worktree and makes the path
// absolute (hook.c:163-165), but a relative core.hooksPath, such as husky's
// ".husky/_", means a different directory in the new worktree: one that is
// missing when the directory is ignored, and one that the target commit
// controls when it is tracked.
func hooksDirOverride(ctx context.Context, runner, hooks git) (string, bool) {
	want, err := hooksDir(ctx, runner)
	if err != nil {
		return "", false
	}

	got, err := hooksDir(ctx, hooks)
	if err != nil || got == want {
		return "", false
	}

	return want, true
}

// hooksDir returns the absolute path of the hooks directory that git finds when
// it runs with runner's working directory and environment.
func hooksDir(ctx context.Context, runner git) (string, error) {
	out, err := runner.query(ctx, "rev-parse", "--path-format=absolute", "--git-path", "hooks")
	if err != nil {
		return "", err
	}

	return strings.TrimSpace(string(out)), nil
}

// signalGuard is the handler that armCleanupSignals arms, from the point of
// view of the code that ends it.
type signalGuard struct {
	disarm  func() (os.Signal, bool)
	release func() (os.Signal, bool)
}

// end stops catching signals and returns err, or dies from the signal that
// arrived, whichever came first. If a signal arrived, cleanup, when it isn't nil,
// runs first, with the signals still caught: a repeated one must not interrupt
// it. A signal that arrives while it runs counts too.
func (g signalGuard) end(err error, cleanup func()) error {
	sig, interrupted := g.disarm()

	if interrupted && cleanup != nil {
		cleanup()
	}

	late, arrived := g.release()
	if !interrupted && arrived {
		sig, interrupted = late, true
	}

	if interrupted {
		dieFromSignal(sig)
	}

	return err
}

// removeRegistered removes the worktree that git registered at the path the
// user gave. It runs only after the "git worktree add" of this run exited 0, so
// that the worktree at the path is the one that git made. If it can't list the
// worktrees or find this one, it warns and removes nothing. It names the
// worktree by the path git registered, which findCreated matches by file
// identity, and not by a spelling of the user's path: the shell's logical
// working directory can differ from the physical one that git and the kernel
// use, and ".." then leads somewhere else.
func (o *addOpts) removeRegistered(runner git) {
	created, _, err := o.locate(context.Background(), runner)
	if err != nil {
		fmt.Fprintln(os.Stderr, "warning: could not remove the new worktree:", err)

		return
	}

	o.remove(runner, created.path, o.pathIsSymlink())
}

// populateGuarded populates the new worktree, under ctx, which the signal handler
// of guard cancels. If that fails, or one of the signals that git cleans up on
// arrives meanwhile, it removes the worktree again, as git's own cleanup does. A
// signal then ends the process as it would have ended git. Once populateGuarded
// returns successfully, the worktree is kept: signals have their usual effect
// again, as they do for git while it runs the hook.
func (o *addOpts) populateGuarded(
	ctx context.Context, guard signalGuard, runner git, path string, seed *seeder,
) (string, error) {
	oid, err := o.populate(ctx, runner.inWorktree(path), seed)
	sig, interrupted := guard.disarm()

	if !interrupted && err == nil {
		// Nothing to clean up. A signal that arrives before the signals get their
		// default action back still counts.
		sig, interrupted = guard.release()
	}

	if interrupted || err != nil {
		// The signals stay protected until the worktree is gone: a second one must
		// not leave half of it behind.
		o.remove(runner, path, o.pathIsSymlink())
	}

	// A signal that arrived while the cleanup after a failed checkout ran counts
	// too: git keeps its handlers armed until its cleanup at exit is done, and
	// re-raises the signal then (builtin/worktree.c:270-292, 483-488).
	late, arrived := guard.release()
	if !interrupted && arrived {
		sig, interrupted = late, true
	}

	if interrupted {
		dieFromSignal(sig)
	}

	return oid, err
}

// pathIsSymlink reports whether the path the user gave for the worktree is
// itself a symbolic link.
func (o *addOpts) pathIsSymlink() bool {
	info, err := os.Lstat(o.paths[0])

	return err == nil && info.Mode()&os.ModeSymlink != 0
}

// runAdd runs "git worktree add --no-checkout" with the user's options, under
// ctx. Git prints its own progress and errors. The caller keeps the first signal
// away from it by passing a ctx that only a repeated signal cancels.
func (o *addOpts) runAdd(ctx context.Context, runner git) error {
	args := []string{cmdWorktree, subAdd, "--no-checkout"}
	args = append(args, o.rebuild()...)

	if o.ownsLock() {
		args = append(args, "--lock", "--reason", "initializing")
	}

	args = append(args, "--")
	args = append(args, o.paths...)

	return runner.run(ctx, args...)
}

// locate returns the registered worktree that runAdd created and all registered
// worktrees. If it can't find the worktree, the worktree it returns is empty.
func (o *addOpts) locate(ctx context.Context, runner git) (worktree, []worktree, error) {
	list, err := listWorktreesIn(ctx, runner)
	if err != nil {
		return worktree{}, nil, err
	}

	created, err := findCreated(list, o.paths[0])

	return created, list, err
}

// populate writes the worktree's files and index, and returns the commit it
// has checked out. inside targets the new worktree. A seed that isn't nil clones
// files from its source before git writes the rest.
//
// When ctx is canceled, populate stops what it started. It returns only after
// everything it started, processes and goroutines alike, has stopped: the caller
// then removes the worktree's directories, and nothing may write into them
// meanwhile. The seed owns the listing that the caller started, and stops it too.
func (o *addOpts) populate(ctx context.Context, inside git, seed *seeder) (string, error) {
	out, err := inside.query(ctx, "rev-parse", "HEAD")
	if err != nil {
		seed.abandon()

		return "", err
	}

	if seed != nil {
		seed.bestEffort(ctx, strings.TrimSpace(string(out)))
	}

	// This is the command and environment of git's own checkout step
	// (builtin/worktree.c:400-410).
	reset := []string{"reset", "--hard", "--no-recurse-submodules"}
	if o.quiet.n > 0 {
		reset = append(reset, "--quiet")
	}

	err = inside.run(ctx, reset...)
	if err != nil {
		return "", err
	}

	return strings.TrimSpace(string(out)), nil
}

// removeWorktree deletes a worktree that could not be populated, as git's own
// cleanup would have: it removes the admin directory and then the worktree
// directory (remove_junk in builtin/worktree.c), and nothing else. Git's cleanup
// is disarmed once "add --no-checkout" returns, so the job falls to add. A branch
// created by -b stays, as in git.
//
// Deleting by path is only safe for the two directories this run created, so
// anything unexpected falls back to "git worktree remove", which does its own
// checks. throughLink says that the path the user gave is a symlink to the
// worktree directory.
func removeWorktree(runner git, path string, throughLink bool) {
	err := removeJunk(runner, path, throughLink)
	if err == nil {
		return
	}

	_, err = runner.query(context.Background(), cmdWorktree, "remove", "--force", "--force", path)
	if err != nil {
		fmt.Fprintln(os.Stderr, "warning: could not remove the new worktree:", err)
	}
}

// removeJunk deletes the admin directory and the directory of the worktree at
// path, after checking that both are what "git worktree add" made.
//
// Git removes the path as the user gave it. When that is a symlink, it empties
// the directory the link leads to and then fails to remove the link itself, so
// both stay. throughLink asks for the same.
func removeJunk(runner git, path string, throughLink bool) error {
	ctx := context.Background()
	inside := runner.inWorktree(path)

	admin, err := adminDir(ctx, inside)
	if err != nil {
		return err
	}

	out, err := inside.query(ctx, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return err
	}

	err = checkJunk(admin, strings.TrimSpace(string(out)), path)
	if err != nil {
		return err
	}

	err = os.RemoveAll(admin)
	if err != nil {
		return fmt.Errorf("remove admin directory: %w", err)
	}

	if throughLink {
		return removeEntries(path)
	}

	err = os.RemoveAll(path)
	if err != nil {
		return fmt.Errorf("remove worktree directory: %w", err)
	}

	return nil
}

// adminDir returns the admin directory of the worktree that inside runs in.
func adminDir(ctx context.Context, inside git) (string, error) {
	out, err := inside.query(ctx, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return "", err
	}

	return strings.TrimSpace(string(out)), nil
}

// removeEntries empties the directory dir and keeps it.
func removeEntries(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("list worktree directory: %w", err)
	}

	for _, entry := range entries {
		err = os.RemoveAll(filepath.Join(dir, entry.Name()))
		if err != nil {
			return fmt.Errorf("empty worktree directory: %w", err)
		}
	}

	return nil
}

var errNotJunk = errors.New("not a directory that git worktree add created")

// checkJunk requires that admin is a real directory directly below
// <common>/worktrees, and that path is a real directory. A symlink in either
// place could lead the removal somewhere else.
func checkJunk(admin, common, path string) error {
	for _, dir := range []string{admin, path} {
		info, err := os.Lstat(dir)
		if err != nil {
			return fmt.Errorf("%w: %w", errNotJunk, err)
		}

		if !info.IsDir() {
			return fmt.Errorf("%w: %s is not a directory", errNotJunk, dir)
		}
	}

	parent, err := os.Stat(filepath.Dir(admin))
	if err != nil {
		return fmt.Errorf("%w: %w", errNotJunk, err)
	}

	registry := filepath.Join(common, "worktrees")

	want, err := os.Stat(registry)
	if err != nil {
		return fmt.Errorf("%w: %w", errNotJunk, err)
	}

	if !os.SameFile(parent, want) {
		return fmt.Errorf("%w: %s is not directly below %s", errNotJunk, admin, registry)
	}

	return nil
}
