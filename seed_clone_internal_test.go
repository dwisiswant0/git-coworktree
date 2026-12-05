//go:build !windows

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix" //nolint:depguard // x/sys is a declared dependency; the tests create FIFOs and read file metadata.

	"go.dw1.io/git-coworktree/internal/reflink" //nolint:depguard // the module's own clone primitive; depguard's default list denies every non-stdlib import.
)

// goodName is the file of openDirFiles that passes every check.
const goodName = "good"

// biggerName is the file of openDirFiles that holds more bytes than the 5-byte
// size most openCases give.
const biggerName = "big"

// The files that eligibleSetup commits.
const (
	keyAutocrlf = "core.autocrlf"
	keyEOL      = "core.eol"

	fileNone = "nothing.txt"
	fileOK   = "ok.txt"
	fileExe  = "run.sh"
	fileDeep = "sub/deep/ok2.txt"
	fileLink = "link"
)

// umaskOf returns the process umask without changing it, which would race with
// the other tests: it creates a file and sees which bits the kernel took away.
func umaskOf(t *testing.T) os.FileMode {
	t.Helper()

	path := filepath.Join(t.TempDir(), "probe")

	err := os.WriteFile(path, nil, 0o777) //nolint:gosec // The mode is the point: it reveals the umask.
	if err != nil {
		t.Fatal(err)
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	return 0o777 &^ info.Mode().Perm()
}

// openDir opens the directory dir and closes it when the test and its
// subtests are done.
func openDir(t *testing.T, dir string) *os.File {
	t.Helper()

	file, err := os.Open(dir) //nolint:gosec // The test's own directory.
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = file.Close() })

	return file
}

// requireClone skips the test unless the file system of dir can clone files.
func requireClone(t *testing.T, dir string) {
	t.Helper()

	src := filepath.Join(dir, "clone-probe-src")
	writeFile(t, src, "probe")

	err := reflink.CloneFile(openDir(t, src), openDir(t, dir), "clone-probe-dst", 0o600)
	if reflink.IsUnsupported(err) {
		t.Skipf("%s can't clone files: %v", dir, err)
	}

	if err != nil {
		t.Fatal(err)
	}
}

// seedFixture is a repository, its source worktree and a new worktree "w" that
// has no files yet. Both share the commit that setup committed.
type seedFixture struct {
	t      *testing.T
	runner git
	repo   string // the source worktree
	wt     string // the new worktree
	oid    string
	umask  os.FileMode
}

// put writes the file rel below the source worktree with exactly mode perm.
func (fix *seedFixture) put(rel, content string, perm os.FileMode) {
	fix.t.Helper()

	path := filepath.Join(fix.repo, rel)

	err := os.MkdirAll(filepath.Dir(path), 0o750)
	if err != nil {
		fix.t.Fatal(err)
	}

	// Directories get the mode git creates them with, so that the directory pass
	// can clone them.
	for dir := filepath.Dir(rel); dir != "."; dir = filepath.Dir(dir) {
		chmod(fix.t, filepath.Join(fix.repo, dir), permDir&^fix.umask)
	}

	put(fix.t, filepath.Dir(path), filepath.Base(path), content, perm)
}

func (fix *seedFixture) git(args ...string) string {
	fix.t.Helper()

	out, err := fix.runner.query(fix.t.Context(), args...)
	if err != nil {
		fix.t.Fatal(err)
	}

	return string(out)
}

// newSeedFixture commits what setup writes to the source worktree on top of the
// first commit that testRepo makes, creates the worktree "w" without checkout,
// and skips the test if the file system can't clone. config holds pairs of
// repository settings.
func newSeedFixture(t *testing.T, setup func(fix *seedFixture), config ...string) *seedFixture {
	t.Helper()

	return newSeedFixtureWith(t, nil, setup, config...)
}

// newSeedFixtureWith is newSeedFixture with more arguments for "git init".
func newSeedFixtureWith(t *testing.T, initArgs []string, setup func(fix *seedFixture), config ...string) *seedFixture {
	t.Helper()

	runner, root := testRepoWith(t, initArgs...)
	requireClone(t, root)

	fix := &seedFixture{t: t, runner: runner, repo: runner.dir, wt: "", oid: "", umask: umaskOf(t)}

	// Without this, "git add" of a CRLF file would warn.
	fix.git("config", "core.safecrlf", "false")

	for pair := range slices.Chunk(config, 2) {
		fix.git("config", pair[0], pair[1])
	}

	setup(fix)
	fix.git("add", "-A")
	fix.git("commit", "-q", "-m", "files")

	fix.wt = addJunk(t, runner, root)
	fix.oid = strings.TrimSpace(fix.git("rev-parse", "HEAD"))

	return fix
}

func (fix *seedFixture) seeder() *seeder {
	src := source{root: fix.repo, git: fix.runner.at(fix.repo)}

	return newSeeder(src, fix.runner.inWorktree(fix.wt), fix.umask, reflink.CloneFile)
}

// serial returns a seeder that clones in sorted order on one worker, so that a
// test knows which call is the probe and which file each call concerns.
func (fix *seedFixture) serial(calls *cloneCalls) *seeder {
	s := fix.seeder()
	s.clone = calls.clone
	s.cloneDir = refuseDirClone
	s.workers = 1

	return s
}

// refuseDirClone fails like a file system without directory clones, so that a
// test of the per-file pass sees every file in it.
func refuseDirClone(_, _ *os.File, name string) error {
	return fmt.Errorf("clone %s: %w", name, unix.EXDEV)
}

// uncloned returns the files that "git diff-files" reports for the new worktree
// after seeding: those missing or differing from its index, which git's reset
// still has to write.
func (fix *seedFixture) uncloned() []string {
	fix.t.Helper()

	out, err := fix.runner.inWorktree(fix.wt).query(fix.t.Context(), "diff-files", "--name-only", "-z")
	if err != nil {
		fix.t.Fatal(err)
	}

	var names []string

	for rec := range splitNUL(out) {
		names = append(names, string(rec))
	}

	slices.Sort(names)

	return names
}

// eligibleSetup writes the files that most seeding tests share.
func eligibleSetup(fix *seedFixture) {
	fix.put(fileOK, "ok\n", 0o644)
	fix.put(fileDeep, "ok too\n", 0o644)
	fix.put(fileExe, "#!/bin/sh\n", 0o755)
	fix.put(fileNone, "", 0o644)
}

func TestSeedClonesEligibleFiles(t *testing.T) {
	t.Parallel()

	fix := newSeedFixture(t, eligibleSetup)

	cloned, err := fix.seeder().seed(t.Context(), fix.oid)
	if err != nil {
		t.Fatal(err)
	}

	// testRepo's first commit is empty, so these files are everything.
	if want := []string{fileNone, fileOK, fileExe, fileDeep}; !slices.Equal(cloned, want) {
		t.Fatalf("cloned = %q, want %q", cloned, want)
	}

	for _, rel := range cloned {
		want, err := os.ReadFile(filepath.Join(fix.repo, rel)) //nolint:gosec // The test's own file.
		if err != nil {
			t.Fatal(err)
		}

		got, err := os.ReadFile(filepath.Join(fix.wt, rel)) //nolint:gosec // The test's own file.
		if err != nil || string(got) != string(want) {
			t.Errorf("%s = %q, %v; want %q", rel, got, err, want)
		}

		srcInfo, _ := os.Stat(filepath.Join(fix.repo, rel))
		dstInfo, _ := os.Stat(filepath.Join(fix.wt, rel))

		if srcInfo.Mode() != dstInfo.Mode() {
			t.Errorf("%s has mode %v, want %v", rel, dstInfo.Mode(), srcInfo.Mode())
		}
	}

	// Refresh recorded the clones, so git has nothing left to do for them.
	if left := fix.uncloned(); len(left) != 0 {
		t.Errorf("git still has to write %q", left)
	}
}

// ineligibleSetup commits files that each break one rule of eligibility.
func ineligibleSetup(fix *seedFixture) {
	eligibleSetup(fix)

	fix.put(".gitattributes", strings.Join([]string{
		"*.filt filter=x", "*.id ident", "*.crlf eol=crlf", "*.in -crlf",
		"auto.txt text=auto eol=lf", "tidy.txt text=auto", "raw.bin -text",
	}, "\n")+"\n", 0o644)

	// Same size as the blob, so only the index tells these apart.
	for _, name := range []string{"modified.txt", "staged.txt", "assume.txt", "skip.txt"} {
		fix.put(name, "before\n", 0o644)
	}

	fix.put("private.txt", "private\n", 0o600)

	for _, name := range []string{"conv.filt", "conv.id", "conv.crlf", "conv.in"} {
		fix.put(name, "x\n", 0o644)
	}

	for _, name := range []string{"auto.txt", "tidy.txt", "raw.bin", "crlf-on-disk.txt"} {
		fix.put(name, "one\ntwo\n", 0o644)
	}

	err := os.Symlink(fileOK, filepath.Join(fix.repo, fileLink))
	if err != nil {
		fix.t.Fatal(err)
	}
}

// TestSeedSkipsIneligibleFiles pins each rule of eligibility against real git
// output: every path below is tracked, and the clones are exactly the files that
// no rule rejects.
func TestSeedSkipsIneligibleFiles(t *testing.T) {
	t.Parallel()

	fix := newSeedFixture(t, ineligibleSetup)

	fix.put("modified.txt", "AFTER!\n", 0o644)
	fix.put("staged.txt", "AFTER!\n", 0o644)
	fix.git("add", "staged.txt")
	fix.git("update-index", "--assume-unchanged", "assume.txt")
	fix.put("assume.txt", "AFTER!\n", 0o644)
	fix.git("update-index", "--skip-worktree", "skip.txt")
	fix.put("skip.txt", "AFTER!\n", 0o644)

	// A CRLF file whose blob has LF passes "update-index --really-refresh" under
	// text=auto eol=lf, so only the size tells it apart.
	fix.put("crlf-on-disk.txt", "one\r\ntwo\r\n", 0o644)

	cloned, err := fix.seeder().seed(t.Context(), fix.oid)
	if err != nil {
		t.Fatal(err)
	}

	// The attribute rules keep their files out; "text" and "-text" don't.
	want := []string{
		".gitattributes", "auto.txt", "conv.in", fileNone, fileOK, "raw.bin", fileExe, fileDeep, "tidy.txt",
	}
	if !slices.Equal(cloned, want) {
		t.Errorf("cloned = %q, want %q", cloned, want)
	}

	for _, rel := range []string{
		"modified.txt", "staged.txt", "assume.txt", "skip.txt", "private.txt", "conv.filt", "conv.id",
		"conv.crlf", "crlf-on-disk.txt", fileLink,
	} {
		_, err := os.Lstat(filepath.Join(fix.wt, rel))
		if !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s exists in the new worktree (%v), want it left for git", rel, err)
		}
	}
}

func TestSeedSkipsSetgidFile(t *testing.T) {
	t.Parallel()

	fix := newSeedFixture(t, eligibleSetup)
	setgid(t, filepath.Join(fix.repo, fileOK))

	cloned, err := fix.seeder().seed(t.Context(), fix.oid)
	if err != nil {
		t.Fatal(err)
	}

	if want := []string{fileNone, fileExe, fileDeep}; !slices.Equal(cloned, want) {
		t.Errorf("cloned = %q, want %q", cloned, want)
	}
}

// configCase is a repository setting and whether seeding clones with it.
type configCase struct {
	name   string
	config []string
	want   bool
}

func configCases() []configCase {
	return []configCase{
		{name: "default", config: nil, want: true},
		{name: "core.autocrlf=input", config: []string{keyAutocrlf, "input"}, want: true},
		{name: "core.autocrlf=INPUT", config: []string{keyAutocrlf, "INPUT"}, want: true},
		{name: "core.autocrlf=false", config: []string{keyAutocrlf, "false"}, want: true},
		{name: "core.eol=lf", config: []string{keyEOL, "lf"}, want: true},
		{name: "core.eol=native", config: []string{keyEOL, "native"}, want: true},
		{name: "core.autocrlf=true", config: []string{keyAutocrlf, "true"}, want: false},
		{name: "core.autocrlf=yes", config: []string{keyAutocrlf, "yes"}, want: false},
		{name: "core.eol=crlf", config: []string{keyEOL, valueCRLF}, want: true},
		{name: "core.eol=CRLF", config: []string{keyEOL, "CRLF"}, want: true},
		{
			name: "core.autocrlf=true and core.eol=crlf", config: []string{keyAutocrlf, "true", keyEOL, valueCRLF},
			want: false,
		},
		{name: "core.sparseCheckout", config: []string{"core.sparseCheckout", "true"}, want: false},
	}
}

func TestSeedConfig(t *testing.T) {
	t.Parallel()

	for _, tcase := range configCases() {
		t.Run(tcase.name, func(t *testing.T) {
			t.Parallel()

			fix := newSeedFixture(t, eligibleSetup, tcase.config...)

			cloned, err := fix.seeder().seed(t.Context(), fix.oid)
			if err != nil {
				t.Fatal(err)
			}

			if got := len(cloned) > 0; got != tcase.want {
				t.Errorf("cloned %q; want clones: %v", cloned, tcase.want)
			}
		})
	}
}

// TestSeedSparseWritesNoIndex checks that a sparse worktree is left alone: the
// index is what reset would trust, and read-tree would have created it.
func TestSeedSparseWritesNoIndex(t *testing.T) {
	t.Parallel()

	fix := newSeedFixture(t, eligibleSetup, "core.sparseCheckout", "true")

	_, err := fix.seeder().seed(t.Context(), fix.oid)
	if err != nil {
		t.Fatal(err)
	}

	index, err := fix.runner.inWorktree(fix.wt).
		query(t.Context(), "rev-parse", "--path-format=absolute", "--git-path", "index")
	if err != nil {
		t.Fatal(err)
	}

	_, err = os.Stat(strings.TrimSpace(string(index)))
	if !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the new worktree has an index (%v), want none", err)
	}
}

// cloneCalls wraps the real clone primitive: it counts calls, and lets a test
// fail a call before the real clone or edit files after it.
type cloneCalls struct {
	calls  atomic.Int32
	before func(call int, name string) error
	after  func(call int, name string)
}

func newCloneCalls(before func(call int, name string) error, after func(call int, name string)) *cloneCalls {
	return &cloneCalls{calls: atomic.Int32{}, before: before, after: after}
}

func (c *cloneCalls) clone(src, dstDir *os.File, name string, perm os.FileMode) error {
	call := int(c.calls.Add(1))

	if c.before != nil {
		err := c.before(call, name)
		if err != nil {
			return err
		}
	}

	err := reflink.CloneFile(src, dstDir, name, perm)
	if err != nil {
		return fmt.Errorf("clone %s: %w", name, err)
	}

	if c.after != nil {
		c.after(call, name)
	}

	return nil
}

// failCall returns a "before" hook that fails the call with number call.
func failCall(call int, err error) func(int, string) error {
	return func(got int, _ string) error {
		if got == call {
			return fmt.Errorf("clone: %w", err)
		}

		return nil
	}
}

func TestSeedStopsSilentlyWhenUnsupported(t *testing.T) {
	t.Parallel()

	fix := newSeedFixture(t, eligibleSetup)
	calls := newCloneCalls(func(int, string) error { return fmt.Errorf("clone: %w", unix.EXDEV) }, nil)

	cloned, err := fix.serial(calls).seed(t.Context(), fix.oid)
	if err != nil {
		t.Errorf("seed error = %v, want none: an unsupported file system isn't worth a warning", err)
	}

	if len(cloned) != 0 || calls.calls.Load() != 1 {
		t.Errorf("cloned %q in %d calls, want none in one: the probe stops seeding", cloned, calls.calls.Load())
	}
}

func TestSeedLeavesFileAfterProbe(t *testing.T) {
	t.Parallel()

	fix := newSeedFixture(t, eligibleSetup)
	calls := newCloneCalls(failCall(2, unix.EXDEV), nil)

	cloned, err := fix.serial(calls).seed(t.Context(), fix.oid)
	if err != nil {
		t.Fatal(err)
	}

	// The root's files come first: nothing.txt, then ok.txt (failing), run.sh.
	if want := []string{fileNone, fileExe, fileDeep}; !slices.Equal(cloned, want) {
		t.Errorf("cloned = %q, want %q", cloned, want)
	}

	if want := []string{fileOK}; !slices.Equal(fix.uncloned(), want) {
		t.Errorf("left for git = %q, want %q", fix.uncloned(), want)
	}
}

func TestSeedLeavesFileOnOtherErrors(t *testing.T) {
	t.Parallel()

	fix := newSeedFixture(t, eligibleSetup)

	// The failing call is the first, so no clone has succeeded yet. Only an
	// "unsupported" error would stop seeding then.
	calls := newCloneCalls(failCall(1, unix.EIO), nil)

	cloned, err := fix.serial(calls).seed(t.Context(), fix.oid)
	if err != nil {
		t.Fatal(err)
	}

	if want := []string{fileOK, fileExe, fileDeep}; !slices.Equal(cloned, want) {
		t.Errorf("cloned = %q, want %q", cloned, want)
	}

	if want := []string{fileNone}; !slices.Equal(fix.uncloned(), want) {
		t.Errorf("left for git = %q, want %q", fix.uncloned(), want)
	}
}

func TestSeedStopsWithAWarningWhenOutOfSpace(t *testing.T) {
	t.Parallel()

	for _, errno := range []error{unix.ENOSPC, unix.EDQUOT} {
		t.Run(errno.Error(), func(t *testing.T) {
			t.Parallel()

			fix := newSeedFixture(t, eligibleSetup)
			calls := newCloneCalls(failCall(3, errno), nil)

			cloned, err := fix.serial(calls).seed(t.Context(), fix.oid)
			if !errors.Is(err, errno) {
				t.Fatalf("seed error = %v, want %v", err, errno)
			}

			// Clones that succeeded before stay and are recorded by refresh.
			if want := []string{fileNone, fileOK}; !slices.Equal(cloned, want) {
				t.Errorf("cloned = %q, want %q", cloned, want)
			}

			if calls.calls.Load() != 3 {
				t.Errorf("%d clone calls, want 3: seeding stops at the error", calls.calls.Load())
			}

			if want := []string{fileExe, fileDeep}; !slices.Equal(fix.uncloned(), want) {
				t.Errorf("left for git = %q, want %q", fix.uncloned(), want)
			}
		})
	}
}

// TestSeedCanceled cancels seeding while every worker is inside a clone. seed
// must wait for those clones, take no further file, and report the cause of the
// cancellation: its caller removes the directories next, and nothing may write
// into them by then.
func TestSeedCanceled(t *testing.T) {
	t.Parallel()

	fix := newSeedFixture(t, func(fix *seedFixture) {
		for dir := range 12 {
			fix.put(fmt.Sprintf("d%02d/a.txt", dir), "a\n", 0o644)
			fix.put(fmt.Sprintf("d%02d/b.txt", dir), "b\n", 0o644)
		}
	})

	var calls, finished atomic.Int32

	// Each clone takes a token from release, or sees it closed.
	entered := make(chan struct{}, 100)
	release := make(chan struct{}, 1)
	seed := fix.seeder()
	seed.cloneDir = refuseDirClone
	seed.clone = func(src, dstDir *os.File, name string, perm os.FileMode) error {
		calls.Add(1)

		entered <- struct{}{}

		<-release

		defer finished.Add(1)

		return fmt.Errorf("clone %s: %w", name, reflink.CloneFile(src, dstDir, name, perm))
	}

	ctx, cancel := context.WithCancelCause(t.Context())
	result := make(chan error, 1)

	go func() {
		_, err := seed.seed(ctx, fix.oid)
		result <- err
	}()

	for range seedWorkers {
		<-entered
	}

	cancel(errCanceled)

	// One clone ends, which frees a worker to see the cancellation. seed must
	// still wait for the others.
	release <- struct{}{}

	select {
	case err := <-result:
		t.Fatalf("seed returned (%v) while %d clones were running", err, seedWorkers-1)
	case <-time.After(200 * time.Millisecond):
	}

	close(release)

	err := <-result
	if !errors.Is(err, errCanceled) {
		t.Errorf("seed error = %v, want the cancellation cause", err)
	}

	if calls.Load() != seedWorkers || finished.Load() != seedWorkers {
		t.Errorf("%d clones started and %d finished, want %d of each: no file after the cancellation",
			calls.Load(), finished.Load(), seedWorkers)
	}
}

var errCanceled = errors.New("canceled by the test")

// differCase changes the source file or the clone of ok.txt at the moment of the
// clone, and the clone must not stay, with the exception that sourceMode says.
type differCase struct {
	name string
	// change edits the source file or the new clone.
	change func(t *testing.T, src, dst string)
	// beforeClone says whether change runs before the real clone, so that the
	// clone copies the edited source, or after it, so that it edits the clone.
	beforeClone bool
	// sourceMode says that change only edits the source's mode, which a clone
	// has only where cloning copies it (see cloneCopiesMode).
	sourceMode bool
}

// cloneCopiesMode reports whether a clone has the source's mode, xattrs and BSD
// flags. clonefile on darwin copies them, so a source that changed its mode after
// the check gives a clone with the wrong mode. On Linux, the primitive creates the
// destination with git's mode and FICLONE copies the data only, so the clone has
// git's mode whatever the source's is.
func cloneCopiesMode() bool {
	return runtime.GOOS == "darwin"
}

func differCases() []differCase {
	return []differCase{
		{name: "source gains a CR", beforeClone: true, sourceMode: false, change: func(t *testing.T, src, _ string) {
			t.Helper()
			writeFile(t, src, "ok\r\n")
		}},
		{name: "source shrinks", beforeClone: true, sourceMode: false, change: func(t *testing.T, src, _ string) {
			t.Helper()
			writeFile(t, src, "o")
		}},
		{name: "source mode changes", beforeClone: true, sourceMode: true, change: func(t *testing.T, src, _ string) {
			t.Helper()
			chmod(t, src, 0o600)
		}},
		{name: "clone grows", beforeClone: false, sourceMode: false, change: func(t *testing.T, _, dst string) {
			t.Helper()
			writeFile(t, dst, "ok\nmore\n")
		}},
		{name: "clone mode changes", beforeClone: false, sourceMode: false, change: func(t *testing.T, _, dst string) {
			t.Helper()
			chmod(t, dst, 0o600)
		}},
	}
}

// TestSeedRemovesClonesThatDiffer covers the window between the source's check
// and the clone: the source changes, and a clone that differs from what git would
// write must not stay.
func TestSeedRemovesClonesThatDiffer(t *testing.T) {
	t.Parallel()

	for _, tcase := range differCases() {
		t.Run(tcase.name, func(t *testing.T) {
			t.Parallel()

			fix := newSeedFixture(t, eligibleSetup)
			src, dst := filepath.Join(fix.repo, fileOK), filepath.Join(fix.wt, fileOK)
			edit := func(_ int, name string) {
				if name == fileOK {
					tcase.change(t, src, dst)
				}
			}

			calls := newCloneCalls(nil, edit)
			if tcase.beforeClone {
				calls = newCloneCalls(func(call int, name string) error {
					edit(call, name)

					return nil
				}, nil)
			}

			cloned, err := fix.serial(calls).seed(t.Context(), fix.oid)
			if err != nil {
				t.Fatal(err)
			}

			if tcase.sourceMode && !cloneCopiesMode() {
				assertCleanClone(t, fix, cloned)

				return
			}

			_, err = os.Lstat(dst)
			if !errors.Is(err, os.ErrNotExist) {
				t.Errorf("the differing clone stays in the new worktree (%v)", err)
			}

			// The rest is unaffected, and ok.txt isn't reported.
			if want := []string{fileNone, fileExe, fileDeep}; !slices.Equal(cloned, want) {
				t.Errorf("cloned = %q, want %q", cloned, want)
			}
		})
	}
}

// assertCleanClone checks that ok.txt was cloned although the source's mode
// changed: the clone has git's mode, the blob's bytes, and is reported.
func assertCleanClone(t *testing.T, fix *seedFixture, cloned []string) {
	t.Helper()

	dst := filepath.Join(fix.wt, fileOK)

	info, err := os.Lstat(dst)
	if err != nil {
		t.Fatalf("the clone is missing: %v", err)
	}

	if want := permFile &^ fix.umask; info.Mode().Perm() != want || !info.Mode().IsRegular() {
		t.Errorf("the clone has mode %v, want a regular file with %v", info.Mode(), want)
	}

	got, err := os.ReadFile(dst) //nolint:gosec // The test's own file.
	if err != nil || string(got) != "ok\n" {
		t.Errorf("the clone holds %q (%v), want the blob's bytes", got, err)
	}

	if want := []string{fileNone, fileOK, fileExe, fileDeep}; !slices.Equal(cloned, want) {
		t.Errorf("cloned = %q, want %q", cloned, want)
	}
}

// TestSeedWithWorkers runs the real worker pool over many directories.
func TestSeedWithWorkers(t *testing.T) {
	t.Parallel()

	const dirs = 40

	var want []string

	fix := newSeedFixture(t, func(fix *seedFixture) {
		for dir := range dirs {
			for _, name := range []string{"a", "b", "c"} {
				rel := fmt.Sprintf("d%02d/e%d/%s.txt", dir, dir%3, name)
				fix.put(rel, rel+"\n", 0o644)

				want = append(want, rel)
			}
		}
	})

	slices.Sort(want)

	cloned, err := fix.seeder().seed(t.Context(), fix.oid)
	if err != nil {
		t.Fatal(err)
	}

	if !slices.Equal(cloned, want) {
		t.Errorf("cloned %d files, want %d", len(cloned), len(want))
	}

	if left := fix.uncloned(); len(left) != 0 {
		t.Errorf("git still has to write %q", left)
	}
}

// openCase is a call of openCheckoutFile on a file of openDirFiles.
type openCase struct {
	name string
	size int64
	want os.FileMode
	ok   bool
}

func openCases(want os.FileMode) []openCase {
	return []openCase{
		{name: goodName, size: 5, want: want, ok: true},
		{name: biggerName, size: -1, want: want, ok: true},
		{name: biggerName, size: 5, want: want, ok: false},
		{name: goodName, size: 6, want: want, ok: false},
		{name: goodName, size: 5, want: 0o600, ok: false},
		{name: "private", size: 5, want: want, ok: false},
		{name: fileLink, size: 5, want: want, ok: false},
		{name: "dir", size: 5, want: want, ok: false},
		{name: "fifo", size: 0, want: 0o600, ok: false},
		{name: "missing", size: 5, want: want, ok: false},
	}
}

// openDirFiles creates the files that openCases name, with the mode want for
// "good" and "big".
func openDirFiles(t *testing.T, want os.FileMode) string {
	t.Helper()

	dir := t.TempDir()

	put(t, dir, goodName, "12345", want)
	put(t, dir, biggerName, "123456", want)
	put(t, dir, "private", "12345", 0o600)

	err := os.Symlink(goodName, filepath.Join(dir, fileLink))
	if err != nil {
		t.Fatal(err)
	}

	err = os.Mkdir(filepath.Join(dir, "dir"), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	err = unix.Mkfifo(filepath.Join(dir, "fifo"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	return dir
}

func TestOpenCheckoutFile(t *testing.T) {
	t.Parallel()

	want := os.FileMode(0o666) &^ umaskOf(t)
	parent := openDir(t, openDirFiles(t, want))

	for _, tcase := range openCases(want) {
		t.Run(fmt.Sprintf("%s size %d mode %o", tcase.name, tcase.size, tcase.want), func(t *testing.T) {
			t.Parallel()

			// A plain open of the FIFO would block forever.
			file := openCheckoutFile(parent, tcase.name, tcase.size, tcase.want)
			if file != nil {
				_ = file.Close()
			}

			if (file != nil) != tcase.ok {
				t.Errorf("openCheckoutFile opened = %v, want %v", file != nil, tcase.ok)
			}
		})
	}
}

// cloneCase prepares the clone "clone" in a directory and says whether
// keepClone keeps it, for a blob of 5 bytes.
type cloneCase struct {
	name  string
	setup func(t *testing.T, dir string, want os.FileMode)
	keep  bool
}

func cloneCases() []cloneCase {
	return []cloneCase{
		{name: "matches", keep: true, setup: func(t *testing.T, dir string, want os.FileMode) {
			t.Helper()
			put(t, dir, "clone", "12345", want)
		}},
		{name: "wrong size", keep: false, setup: func(t *testing.T, dir string, want os.FileMode) {
			t.Helper()
			put(t, dir, "clone", "1234", want)
		}},
		{name: "wrong mode", keep: false, setup: func(t *testing.T, dir string, _ os.FileMode) {
			t.Helper()
			put(t, dir, "clone", "12345", 0o600)
		}},
		{name: "executable", keep: false, setup: func(t *testing.T, dir string, _ os.FileMode) {
			t.Helper()
			put(t, dir, "clone", "12345", 0o777)
		}},
		{name: "setgid", keep: false, setup: func(t *testing.T, dir string, want os.FileMode) {
			t.Helper()
			put(t, dir, "clone", "12345", want)
			setgid(t, filepath.Join(dir, "clone"))
		}},
		{name: "symlink", keep: false, setup: func(t *testing.T, dir string, want os.FileMode) {
			t.Helper()
			put(t, dir, "target", "12345", want)

			err := os.Symlink("target", filepath.Join(dir, "clone"))
			if err != nil {
				t.Fatal(err)
			}
		}},
	}
}

func TestKeepClone(t *testing.T) {
	t.Parallel()

	want := os.FileMode(0o666) &^ umaskOf(t)

	for _, tcase := range cloneCases() {
		t.Run(tcase.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			tcase.setup(t, dir, want)

			kept, err := keepClone(openDir(t, dir), "clone", 5, want)
			if err != nil {
				t.Fatal(err)
			}

			if kept != tcase.keep {
				t.Errorf("keepClone = %v, want %v", kept, tcase.keep)
			}

			_, err = os.Lstat(filepath.Join(dir, "clone"))
			if exists := err == nil; exists != tcase.keep {
				t.Errorf("the clone exists = %v after keepClone, want %v", exists, tcase.keep)
			}
		})
	}
}

// TestKeepCloneUnremovable covers a clone that is no file and can't be
// removed as one: seeding must stop instead of leaving it unchecked.
func TestKeepCloneUnremovable(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	err := os.Mkdir(filepath.Join(dir, "clone"), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	kept, err := keepClone(openDir(t, dir), "clone", 5, 0o644)
	if kept || err == nil {
		t.Errorf("keepClone of a directory = %v, %v; want false and an error", kept, err)
	}
}

// TestKeepCloneMissing covers a clone that is gone by the time it is checked.
func TestKeepCloneMissing(t *testing.T) {
	t.Parallel()

	kept, err := keepClone(openDir(t, t.TempDir()), "gone", 1, 0o644)
	if kept || err != nil {
		t.Errorf("keepClone of a missing file = %v, %v; want false, nil", kept, err)
	}
}

// TestKeepCloneOfCRLFForm covers a CRLF-form clone, which is larger than its blob:
// its size isn't checked, and its mode is.
func TestKeepCloneOfCRLFForm(t *testing.T) {
	t.Parallel()

	want := os.FileMode(0o666) &^ umaskOf(t)
	dir := t.TempDir()
	put(t, dir, "clone", "one\r\ntwo\r\n", want)

	kept, err := keepClone(openDir(t, dir), "clone", -1, want)
	if err != nil || !kept {
		t.Errorf("keepClone of a CRLF-form clone = %v, %v; want it kept", kept, err)
	}
}

// crlfName is the clone that TestRemoveMismatchedBatch treats as a CRLF-form file.
const crlfName = "crlf"

// modeName is the clone that TestRemoveMismatchedBatch makes with a mode that
// checkout doesn't write.
const modeName = "mode"

// TestRemoveMismatchedBatch covers the removal before git's refresh: of the
// clones of 5-byte blobs, only the regular file with checkout's mode and that
// size stays, and a CRLF-form clone goes whatever it holds. A clone that is gone
// needs nothing, and the paths that go are returned.
func TestRemoveMismatchedBatch(t *testing.T) {
	t.Parallel()

	umask := umaskOf(t)
	want := permFile &^ umask
	dir := t.TempDir()

	put(t, dir, "ok", "12345", want)
	put(t, dir, modeName, "12345", want^0o020)
	put(t, dir, "size", "123456", want)
	put(t, dir, crlfName, "12345", want)

	err := os.Symlink("ok", filepath.Join(dir, fileLink))
	if err != nil {
		t.Fatal(err)
	}

	err = unix.Mkfifo(filepath.Join(dir, "fifo"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	stays := map[string]bool{
		"ok": true, modeName: false, "size": false, "fifo": false, crlfName: false, "absent": false, fileLink: false,
	}
	files := make([]seedFile, 0, len(stays))

	for name := range stays {
		files = append(files, seedFile{path: name, size: 5, oid: nil, exec: false, crlfForm: name == crlfName})
	}

	removed, err := removeMismatchedBatch(openRoot(t, dir), batch{dir: ".", files: files}, umask)
	if err != nil {
		t.Fatal(err)
	}

	slices.Sort(removed)

	if want := []string{crlfName, "fifo", fileLink, modeName, "size"}; !slices.Equal(removed, want) {
		t.Errorf("removeMismatchedBatch removed %q, want %q", removed, want)
	}

	for name, want := range stays {
		_, err = os.Lstat(filepath.Join(dir, name))
		if exists := err == nil; exists != want {
			t.Errorf("%s exists = %v after removeMismatchedBatch, want %v", name, exists, want)
		}
	}
}

// TestRemoveMismatchedBatchUnremovable covers a clone that is no file and can't be removed
// as one: the refresh must not run while it is there.
func TestRemoveMismatchedBatchUnremovable(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	err := os.Mkdir(filepath.Join(dir, "clone"), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	clone := []seedFile{{path: "clone", size: 5, exec: false}}

	_, err = removeMismatchedBatch(openRoot(t, dir), batch{dir: ".", files: clone}, 0)
	if err == nil {
		t.Error("removeMismatchedBatch of a directory succeeded, want an error")
	}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()

	err := os.WriteFile(path, []byte(content), 0o600)
	if err != nil {
		t.Fatal(err)
	}
}

func chmod(t *testing.T, path string, perm os.FileMode) {
	t.Helper()

	err := os.Chmod(path, perm)
	if err != nil {
		t.Fatal(err)
	}
}

// put writes the file name in dir with exactly the mode perm.
func put(t *testing.T, dir, name, content string, perm os.FileMode) {
	t.Helper()

	writeFile(t, filepath.Join(dir, name), content)
	chmod(t, filepath.Join(dir, name), perm)
}

// setgid sets the setgid bit on path, and skips the test where the system
// doesn't let this user: macOS drops the bit without an error for a file whose
// group the user isn't in. A directory's group is the new file's group on BSD,
// so the file gets the user's own first.
func setgid(t *testing.T, path string) {
	t.Helper()

	err := os.Chown(path, -1, os.Getgid())
	if err != nil {
		t.Skipf("this user can't join its own group here: %v", err)
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	chmod(t, path, info.Mode().Perm()|os.ModeSetgid)

	info, err = os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	if info.Mode()&os.ModeSetgid == 0 {
		t.Skip("this user can't set the setgid bit here")
	}
}
