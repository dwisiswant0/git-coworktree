//go:build darwin

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix" //nolint:depguard // x/sys is a declared dependency; the tests name errnos.

	"go.dw1.io/git-coworktree/internal/reflink" //nolint:depguard // the module's own clone primitive; depguard's default list denies every non-stdlib import.
)

// The names of the tops of dirsSetup, as the clone primitive sees them: the name
// inside the parent directory.
const (
	topPure  = "pure"
	topMixed = "clean"
	topExec  = "exe"
)

// dirsSetup commits three directories that the directory pass clones whole,
// "pure", "mixed/clean" and "exe", and files that stay for the per-file pass:
// one beside a top, one in a directory with the wrong mode, and one at the root.
func dirsSetup(fix *seedFixture) {
	fix.put("root.txt", "root\n", 0o644)
	fix.put("pure/a.txt", "a\n", 0o644)
	fix.put("pure/sub/b.txt", "b\n", 0o644)
	fix.put("pure/sub/deep/c.txt", "c\n", 0o644)
	fix.put("mixed/x.txt", "x\n", 0o644)
	fix.put("mixed/clean/y.txt", "y\n", 0o644)
	fix.put("exe/run.sh", "#!/bin/sh\n", 0o755)
	fix.put("private/f.txt", "f\n", 0o644)
	chmod(fix.t, filepath.Join(fix.repo, "private"), 0o700)
}

// dirsFiles are the files that dirsSetup commits, sorted.
func dirsFiles() []string {
	return []string{
		"exe/run.sh", "mixed/clean/y.txt", "mixed/x.txt", "private/f.txt", "pure/a.txt", "pure/sub/b.txt",
		"pure/sub/deep/c.txt", "root.txt",
	}
}

// dirsFixture is dirsSetup with an untracked file in "mixed", which makes
// "mixed" impure and leaves "mixed/clean" a top. config holds pairs of
// repository settings.
func dirsFixture(t *testing.T, config ...string) *seedFixture {
	t.Helper()

	fix := newSeedFixture(t, dirsSetup, config...)
	fix.put("mixed/untracked.log", "untracked\n", 0o644)

	return fix
}

// dirsSeeder returns a seeder with one worker, so that the tops are cloned in
// the order of their names, and cloneDir wrapped by wrap if it isn't nil.
func (fix *seedFixture) dirsSeeder(wrap func(srcParent, dstParent *os.File, name string) error) *seeder {
	seed := fix.seeder()
	seed.workers = 1

	if wrap != nil {
		seed.cloneDir = wrap
	}

	return seed
}

func TestSeedClonesDirectories(t *testing.T) {
	t.Parallel()

	fix := dirsFixture(t)
	seed := fix.seeder()

	cloned, err := seed.seed(t.Context(), fix.oid)
	if err != nil {
		t.Fatal(err)
	}

	if !slices.Equal(cloned, dirsFiles()) {
		t.Errorf("cloned = %q, want %q", cloned, dirsFiles())
	}

	// pure/ holds three files, mixed/clean one, exe one.
	if seed.inTops != 5 {
		t.Errorf("%d files came with a directory clone, want 5", seed.inTops)
	}

	if left := fix.uncloned(); len(left) != 0 {
		t.Errorf("git still has to write %q", left)
	}

	for _, rel := range []string{"mixed/untracked.log"} {
		_, err = os.Lstat(filepath.Join(fix.wt, rel))
		if !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s is in the new worktree (%v)", rel, err)
		}
	}

	// The directory that has the wrong mode in the source gets git's.
	info, err := os.Stat(filepath.Join(fix.wt, "private"))
	if err != nil || info.Mode().Perm() != permDir&^fix.umask {
		t.Errorf("private is %v (%v), want mode %v", info.Mode().Perm(), err, permDir&^fix.umask)
	}
}

// injectIntoTop returns a cloneDir that changes the source just before the clone
// of the top "pure" in the way that edit says.
func injectIntoTop(fix *seedFixture, edit func(fix *seedFixture)) func(src, dst *os.File, name string) error {
	return func(srcParent, dstParent *os.File, name string) error {
		if name == topPure {
			edit(fix)
		}

		return reflink.CloneDir(srcParent, dstParent, name)
	}
}

// TestSeedRemovesWhatTheSourceGainedBeforeTheClone is the injection test: a file,
// a symlink and a directory appear in the source after the scan, and none may
// stay in the new worktree.
func TestSeedRemovesWhatTheSourceGainedBeforeTheClone(t *testing.T) {
	t.Parallel()

	fix := dirsFixture(t)
	seed := fix.dirsSeeder(injectIntoTop(fix, func(fix *seedFixture) {
		fix.put("pure/gained.txt", "gained\n", 0o644)
		fix.put("pure/newdir/inner.txt", "inner\n", 0o644)

		err := os.Symlink("a.txt", filepath.Join(fix.repo, "pure/sub/link"))
		if err != nil {
			fix.t.Fatal(err)
		}
	}))

	cloned, err := seed.seed(t.Context(), fix.oid)
	if err != nil {
		t.Fatal(err)
	}

	for _, rel := range []string{"pure/gained.txt", "pure/newdir", "pure/sub/link"} {
		_, err = os.Lstat(filepath.Join(fix.wt, rel))
		if !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s stays in the new worktree (%v)", rel, err)
		}
	}

	if !slices.Equal(cloned, dirsFiles()) {
		t.Errorf("cloned = %q, want %q", cloned, dirsFiles())
	}
}

// patchOff is the value of patchConfigKey that leaves the recording of the
// clones to git's refresh.
const patchOff = "false"

// changeCase edits the source just before the top "pure" is cloned.
type changeCase struct {
	name string
	edit func(fix *seedFixture)
	// unrecorded are the files whose clones carry the change. Their index
	// entries must keep no stat, so that git's reset writes them.
	unrecorded []string
	// refreshRemoves are the unrecorded files that removeMismatchedClones
	// deletes before git's refresh, because the refresh would miss their
	// metadata or keep a wrong size. They are then absent from the cloned
	// list. A file the source lost is already absent, so that pass leaves
	// the cloned list alone.
	refreshRemoves []string
	// inTops is how many files came with a directory clone.
	inTops int
}

func changeCases() []changeCase {
	return []changeCase{
		{
			name:           "a file's mode",
			unrecorded:     []string{"pure/a.txt"},
			refreshRemoves: []string{"pure/a.txt"},
			inTops:         5,
			edit: func(fix *seedFixture) {
				chmod(fix.t, filepath.Join(fix.repo, "pure/a.txt"), 0o600)
			},
		},
		{
			name:           "a file's size",
			unrecorded:     []string{"pure/sub/b.txt"},
			refreshRemoves: []string{"pure/sub/b.txt"},
			inTops:         5,
			edit: func(fix *seedFixture) {
				writeFile(fix.t, filepath.Join(fix.repo, "pure/sub/b.txt"), "longer than the blob\n")
			},
		},
		{
			name:           "a file's extended attributes",
			unrecorded:     []string{"pure/a.txt"},
			refreshRemoves: []string{"pure/a.txt"},
			inTops:         5,
			edit: func(fix *seedFixture) {
				setxattr(fix.t, filepath.Join(fix.repo, "pure/a.txt"), "com.example.extra")
			},
		},
		{name: "a file that the source lost", unrecorded: []string{"pure/a.txt"}, inTops: 5, edit: func(fix *seedFixture) {
			err := os.Remove(filepath.Join(fix.repo, "pure/a.txt"))
			if err != nil {
				fix.t.Fatal(err)
			}
		}},
		{name: "a directory's mode", unrecorded: nil, inTops: 2, edit: func(fix *seedFixture) {
			chmod(fix.t, filepath.Join(fix.repo, "pure/sub"), 0o700)
		}},
		{name: "a directory's flags", unrecorded: nil, inTops: 2, edit: func(fix *seedFixture) {
			setFlag(fix.t, filepath.Join(fix.repo, "pure/sub/deep"))
		}},
		{name: "a directory's extended attributes", unrecorded: nil, inTops: 2, edit: func(fix *seedFixture) {
			setxattr(fix.t, filepath.Join(fix.repo, "pure/sub"), "com.example.extra")
		}},
	}
}

// swapForSymlink returns an edit that replaces the source directory rel with a
// symlink to target.
func swapForSymlink(rel, target string) func(fix *seedFixture) {
	return func(fix *seedFixture) {
		path := filepath.Join(fix.repo, rel)

		err := os.RemoveAll(path)
		if err != nil {
			fix.t.Fatal(err)
		}

		err = os.Symlink(target, path)
		if err != nil {
			fix.t.Fatal(err)
		}
	}
}

// TestSeedSurvivesATopSwappedForASymlink swaps a top for a symlink after the
// scan. clonefile copies the symlink, and the cleanup of the clone must not
// follow it: with "pure" pointing at "." the cleanup would have listed the new
// worktree's own root, and removed its .git file as an unexpected entry.
func TestSeedSurvivesATopSwappedForASymlink(t *testing.T) {
	t.Parallel()

	for _, target := range []string{".", "sub", "../elsewhere"} {
		t.Run(target, func(t *testing.T) {
			t.Parallel()

			fix := dirsFixture(t)
			seed := fix.dirsSeeder(injectIntoTop(fix, swapForSymlink(topPure, target)))

			cloned, err := seed.seed(t.Context(), fix.oid)
			if err != nil {
				t.Fatal(err)
			}

			info, err := os.Lstat(filepath.Join(fix.wt, ".git"))
			if err != nil || !info.Mode().IsRegular() {
				t.Errorf("the new worktree's .git is gone or changed (%v)", err)
			}

			// The per-file pass may create the directory, as git would; the symlink
			// must not be left in its place.
			info, err = os.Lstat(filepath.Join(fix.wt, topPure))
			if err == nil && !info.IsDir() {
				t.Errorf("%s is %v in the new worktree, want no symlink", topPure, info.Mode().Type())
			}

			// Nothing of the swapped directory is cloned; the other tops are.
			var want []string

			for _, rel := range dirsFiles() {
				if !strings.HasPrefix(rel, topPure+"/") {
					want = append(want, rel)
				}
			}

			if !slices.Equal(cloned, want) {
				t.Errorf("cloned = %q, want %q", cloned, want)
			}
		})
	}
}

// TestSeedSurvivesADirectorySwappedForASymlink swaps a directory inside the top
// for a symlink after the scan. The clone has the symlink, which the cleanup of
// its parent removes, and nothing below it is followed or kept.
func TestSeedSurvivesADirectorySwappedForASymlink(t *testing.T) {
	t.Parallel()

	fix := dirsFixture(t)
	seed := fix.dirsSeeder(injectIntoTop(fix, swapForSymlink("pure/sub", "..")))

	cloned, err := seed.seed(t.Context(), fix.oid)
	if err != nil {
		t.Fatal(err)
	}

	info, err := os.Lstat(filepath.Join(fix.wt, ".git"))
	if err != nil || !info.Mode().IsRegular() {
		t.Errorf("the new worktree's .git is gone or changed (%v)", err)
	}

	// The per-file pass may create the directory, as git would; the symlink
	// must not be left in its place.
	info, err = os.Lstat(filepath.Join(fix.wt, "pure/sub"))
	if err == nil && !info.IsDir() {
		t.Errorf("pure/sub is %v in the new worktree, want no symlink", info.Mode().Type())
	}

	if slices.ContainsFunc(cloned, func(rel string) bool { return strings.HasPrefix(rel, "pure/sub/") }) {
		t.Errorf("cloned = %q: nothing below the symlink can be", cloned)
	}
}

// TestSeedChecksWhatTheSourceChangedBeforeTheClone covers changes that the
// directory times can't show: the clone copies them, so the checks on the clone
// must catch them, whether the patch of the index or git's refresh records the
// clones. A file whose clone differs is left to git. When git's refresh records
// the clones, that file is removed first if it is still present, because the
// refresh would miss its metadata, so it is not among the clones returned. A
// directory whose source changed makes the whole top go to the per-file pass.
func TestSeedChecksWhatTheSourceChangedBeforeTheClone(t *testing.T) {
	t.Parallel()

	for _, tcase := range changeCases() {
		for _, record := range []struct {
			name   string
			config []string
		}{{"patched", nil}, {"refreshed", []string{patchConfigKey, patchOff}}} {
			t.Run(tcase.name+", "+record.name, func(t *testing.T) {
				t.Parallel()

				fix := dirsFixture(t, record.config...)
				seed := fix.dirsSeeder(injectIntoTop(fix, tcase.edit))

				cloned, err := seed.seed(t.Context(), fix.oid)
				if err != nil {
					t.Fatal(err)
				}

				wantCloned := dirsFiles()
				if record.name == "refreshed" && len(tcase.refreshRemoves) > 0 {
					wantCloned = slices.DeleteFunc(slices.Clone(dirsFiles()), func(rel string) bool {
						return slices.Contains(tcase.refreshRemoves, rel)
					})
				}

				if !slices.Equal(cloned, wantCloned) {
					t.Errorf("cloned = %q, want %q", cloned, wantCloned)
				}

				if seed.inTops != tcase.inTops {
					t.Errorf("%d files came with a directory clone, want %d", seed.inTops, tcase.inTops)
				}

				uncloned := fix.uncloned()
				for _, rel := range dirsFiles() {
					if want := slices.Contains(tcase.unrecorded, rel); slices.Contains(uncloned, rel) != want {
						t.Errorf("%s is left to git = %v, want %v", rel, !want, want)
					}
				}

				info, statErr := os.Stat(filepath.Join(fix.wt, "pure/sub"))
				if statErr != nil || info.Mode().Perm() != permDir&^fix.umask {
					t.Errorf("pure/sub is %v (%v), want git's mode", info.Mode().Perm(), statErr)
				}

				if !xattrsCloneSafe(int(openDir(t, filepath.Join(fix.wt, "pure/sub")).Fd())) {
					t.Error("pure/sub has extended attributes that git doesn't give a directory")
				}
			})
		}
	}
}

// TestSeedChecksTheLeftoversOfAnUntrustedTop covers a directory clone that fails
// its check and can't be removed: what stays of it isn't among the clones, and
// git's refresh must not record any of it. The source makes "pure/sub/deep"
// read-only after the scan, so its clone fails the directory check and nothing
// in it can be removed, and "c.txt" in it has an extended attribute, which only
// a check on the clone sees.
func TestSeedChecksTheLeftoversOfAnUntrustedTop(t *testing.T) {
	t.Parallel()

	const deep = "pure/sub/deep"

	fix := dirsFixture(t, patchConfigKey, patchOff)
	setxattr(t, filepath.Join(fix.repo, deep, "c.txt"), "com.example.extra")

	// The temporary directories can't be removed while these are read-only.
	t.Cleanup(func() {
		for _, root := range []string{fix.repo, fix.wt} {
			_ = os.Chmod(filepath.Join(root, deep), permDir&^fix.umask)
		}
	})

	seed := fix.dirsSeeder(injectIntoTop(fix, func(fix *seedFixture) {
		chmod(fix.t, filepath.Join(fix.repo, deep), 0o555)
	}))

	_, err := seed.seed(t.Context(), fix.oid)
	if err == nil {
		t.Error("seed succeeded, want the error about the clone it couldn't remove")
	}

	if !slices.Contains(fix.uncloned(), deep+"/c.txt") {
		t.Errorf("%s/c.txt, whose clone carries an extended attribute, is recorded", deep)
	}
}

// dirFailure returns a cloneDir that fails the tops that the name set holds with
// err, and counts its calls.
func dirFailure(calls *atomic.Int32, err error, names ...string) func(src, dst *os.File, name string) error {
	return func(srcParent, dstParent *os.File, name string) error {
		calls.Add(1)

		if slices.Contains(names, name) {
			return fmt.Errorf("clone %s: %w", name, err)
		}

		return reflink.CloneDir(srcParent, dstParent, name)
	}
}

func TestSeedLeavesAFailedTopToTheFilePass(t *testing.T) {
	t.Parallel()

	fix := dirsFixture(t)

	var calls atomic.Int32

	seed := fix.dirsSeeder(dirFailure(&calls, unix.EIO, topPure))

	cloned, err := seed.seed(t.Context(), fix.oid)
	if err != nil {
		t.Fatal(err)
	}

	if !slices.Equal(cloned, dirsFiles()) {
		t.Errorf("cloned = %q, want %q", cloned, dirsFiles())
	}

	if seed.inTops != 2 || calls.Load() != 3 {
		t.Errorf("%d files in directory clones after %d calls, want 2 after 3", seed.inTops, calls.Load())
	}
}

func TestSeedStopsDirectoryPassWhenUnsupported(t *testing.T) {
	t.Parallel()

	fix := dirsFixture(t)

	var calls atomic.Int32

	seed := fix.dirsSeeder(dirFailure(&calls, unix.EXDEV, topExec, topMixed, topPure))

	cloned, err := seed.seed(t.Context(), fix.oid)
	if err != nil {
		t.Fatal(err)
	}

	// The file pass probes for itself, and succeeds.
	if !slices.Equal(cloned, dirsFiles()) || seed.inTops != 0 || calls.Load() != 1 {
		t.Errorf("cloned %q, %d in directory clones, %d directory calls; want all files, 0 and 1",
			cloned, seed.inTops, calls.Load())
	}
}

func TestSeedStopsWhenADirectoryCloneIsOutOfSpace(t *testing.T) {
	t.Parallel()

	fix := dirsFixture(t)

	var calls atomic.Int32

	seed := fix.dirsSeeder(dirFailure(&calls, unix.ENOSPC, topMixed))

	cloned, err := seed.seed(t.Context(), fix.oid)
	if !errors.Is(err, unix.ENOSPC) {
		t.Fatalf("seed error = %v, want ENOSPC", err)
	}

	// "exe" came first and stays; nothing of "mixed/clean" is left, and the
	// per-file pass never ran.
	if want := []string{"exe/run.sh"}; !slices.Equal(cloned, want) {
		t.Errorf("cloned = %q, want %q", cloned, want)
	}

	_, statErr := os.Lstat(filepath.Join(fix.wt, "mixed/clean"))
	if !errors.Is(statErr, os.ErrNotExist) {
		t.Errorf("mixed/clean exists (%v) after a failed clone", statErr)
	}
}

// TestSeedCanceledInTheDirectoryPass is TestSeedCanceled for the directory
// pass: seed waits for the clones that run, and starts no other.
func TestSeedCanceledInTheDirectoryPass(t *testing.T) {
	t.Parallel()

	fix := newSeedFixture(t, func(fix *seedFixture) {
		for dir := range 12 {
			fix.put(fmt.Sprintf("d%02d/a.txt", dir), "a\n", 0o644)
		}
	})

	var calls, finished atomic.Int32

	entered := make(chan struct{}, 100)
	release := make(chan struct{}, 1)
	seed := fix.seeder()
	seed.cloneDir = func(srcParent, dstParent *os.File, name string) error {
		calls.Add(1)

		entered <- struct{}{}

		<-release

		defer finished.Add(1)

		return fmt.Errorf("clone %s: %w", name, reflink.CloneDir(srcParent, dstParent, name))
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
		t.Errorf("%d clones started and %d finished, want %d of each", calls.Load(), finished.Load(), seedWorkers)
	}
}

// coverageSetup is a medium synthetic repository: 40 packages with three
// subdirectories of four files and a file of their own. Four packages have an
// untracked file, which makes them impure, and two have a file that a clone
// can't keep, so their subdirectories are tops of their own or files.
func coverageSetup(fix *seedFixture) {
	for pkg := range 40 {
		fix.put(fmt.Sprintf("pkg%02d/own.txt", pkg), "own\n", 0o644)

		for _, sub := range []string{"a", "b", "c"} {
			for file := range 4 {
				fix.put(fmt.Sprintf("pkg%02d/%s/f%d.txt", pkg, sub, file), "content\n", 0o644)
			}
		}
	}

	for _, rel := range []string{"README.md", "go.mod", "Makefile"} {
		fix.put(rel, rel+"\n", 0o644)
	}
}

// TestSeedDirectoryCoverage logs how much of what is cloned came with a
// directory clone, on a repository whose shape resembles a monorepo's.
func TestSeedDirectoryCoverage(t *testing.T) {
	t.Parallel()

	fix := newSeedFixture(t, coverageSetup)

	for _, pkg := range []int{3, 11, 20, 33} {
		fix.put(fmt.Sprintf("pkg%02d/untracked.log", pkg), "untracked\n", 0o644)
	}

	for _, pkg := range []int{7, 25} {
		chmod(t, filepath.Join(fix.repo, fmt.Sprintf("pkg%02d/b/f2.txt", pkg)), 0o600)
	}

	seed := fix.seeder()

	cloned, err := seed.seed(t.Context(), fix.oid)
	if err != nil {
		t.Fatal(err)
	}

	coverage := 100 * float64(seed.inTops) / float64(len(cloned))
	t.Logf("directory-clone coverage: %d of %d cloned files (%.1f%%)", seed.inTops, len(cloned), coverage)

	if coverage < 85 {
		t.Errorf("directory clones held only %.1f%% of the cloned files", coverage)
	}

	if left := fix.uncloned(); len(left) != 2 {
		t.Errorf("git has to write %q, want the two files with the wrong mode", left)
	}
}
