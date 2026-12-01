//go:build darwin

package main

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"golang.org/x/sys/unix" //nolint:depguard // x/sys is a declared dependency; the tests set BSD flags and read directory times.

	"go.dw1.io/git-coworktree/internal/reflink" //nolint:depguard // the module's own clone primitive; depguard's default list denies every non-stdlib import.
)

// dirTree is a source tree for the purity and cleanup tests: files with the
// content of their own path, in directories with the mode git would create.
type dirTree struct {
	t     *testing.T
	root  string
	umask os.FileMode
	files []seedFile
}

// treePaths are the files of every dirTree. The directories "a", "a/b", "c",
// "c/d" and pathCDE are all candidates, and pure until a test spoils one.
const (
	pathABZ = "a/b/z"
	pathAY  = "a/y"
	pathCDE = "c/d/e"
	pathCD  = "c/d"
)

func treePaths() []string {
	return []string{"top.txt", pathAX, pathAY, pathABZ, "c/w", "c/d/v", "c/d/e/u"}
}

func newDirTree(t *testing.T) *dirTree {
	t.Helper()

	tree := &dirTree{t: t, root: t.TempDir(), umask: umaskOf(t), files: nil}
	dirs := map[string]bool{}

	for _, rel := range treePaths() {
		tree.write(rel, rel+"\n")
		tree.files = append(tree.files, seedFile{path: rel, size: int64(len(rel) + 1), exec: false})

		for dir := filepath.Dir(rel); dir != "."; dir = filepath.Dir(dir) {
			dirs[dir] = true
		}
	}

	for dir := range dirs {
		chmod(t, tree.path(dir), permDir&^tree.umask)
	}

	return tree
}

func (tree *dirTree) path(rel string) string { return filepath.Join(tree.root, rel) }

// write creates the file rel with the mode git would give it, and its
// directories.
func (tree *dirTree) write(rel, content string) {
	tree.t.Helper()

	err := os.MkdirAll(filepath.Dir(tree.path(rel)), 0o750)
	if err != nil {
		tree.t.Fatal(err)
	}

	put(tree.t, filepath.Dir(tree.path(rel)), filepath.Base(rel), content, permFile&^tree.umask)
}

// openTestBase opens the directory dir as a base, closed when the test ends.
func openTestBase(t *testing.T, dir string) *base {
	t.Helper()

	opened, err := openBase(dir)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(opened.close)

	return opened
}

// purity scans the tree and returns its pure directories and tops, sorted.
func (tree *dirTree) purity() ([]string, []string) {
	tree.t.Helper()

	src := openTestBase(tree.t, tree.root)
	scans := scanDirs(tree.t.Context(), src, newDirPlan(tree.files), tree.umask, seedWorkers)
	pure, tops := combine(scans)

	var dirs []string

	for dir, ok := range pure {
		if ok {
			dirs = append(dirs, dir)
		}
	}

	slices.Sort(dirs)

	return dirs, tops
}

func setFlag(t *testing.T, path string) {
	t.Helper()

	err := unix.Chflags(path, unix.UF_NODUMP)
	if err != nil {
		t.Fatal(err)
	}
}

// purityCase spoils the tree and says what stays pure.
type purityCase struct {
	name  string
	spoil func(tree *dirTree)
	pure  []string
	tops  []string
}

func allPureDirs() []string { return []string{"a", pathPlus, "c", pathCD, pathCDE} }

func purityCases() []purityCase {
	return []purityCase{
		{name: "nothing spoiled", spoil: func(*dirTree) {}, pure: allPureDirs(), tops: []string{"a", "c"}},
		{name: "a file with the wrong mode", spoil: func(tree *dirTree) {
			chmod(tree.t, tree.path(pathABZ), 0o600)
		}, pure: []string{"c", pathCD, pathCDE}, tops: []string{"c"}},
		{name: "a file with the wrong size", spoil: func(tree *dirTree) {
			tree.write(pathABZ, "much longer than the blob\n")
		}, pure: []string{"c", pathCD, pathCDE}, tops: []string{"c"}},
		// The scan doesn't read a file's extended attributes: the clone's are
		// checked when it is recorded.
		{name: "a file with an extended attribute", spoil: func(tree *dirTree) {
			setxattr(tree.t, tree.path("c/d/e/u"), "com.example.extra")
		}, pure: allPureDirs(), tops: []string{"a", "c"}},
		{name: "a file with a BSD flag", spoil: func(tree *dirTree) {
			setFlag(tree.t, tree.path("c/d/e/u"))
		}, pure: []string{"a", pathPlus}, tops: []string{"a"}},
		{name: "a file with only the provenance attribute", spoil: func(tree *dirTree) {
			setxattr(tree.t, tree.path("c/d/e/u"), provenanceXattr)
		}, pure: allPureDirs(), tops: []string{"a", "c"}},
	}
}

func dirPurityCases() []purityCase {
	return []purityCase{
		{name: "a directory with the wrong mode", spoil: func(tree *dirTree) {
			chmod(tree.t, tree.path(pathCD), 0o700)
		}, pure: []string{"a", pathPlus, pathCDE}, tops: []string{"a", pathCDE}},
		{name: "a directory with an extended attribute", spoil: func(tree *dirTree) {
			setxattr(tree.t, tree.path(pathCDE), "com.example.extra")
		}, pure: []string{"a", pathPlus}, tops: []string{"a"}},
		{name: "a directory with a BSD flag", spoil: func(tree *dirTree) {
			setFlag(tree.t, tree.path(pathCD))
		}, pure: []string{"a", pathPlus, pathCDE}, tops: []string{"a", pathCDE}},
		{name: "a symlink in a directory", spoil: func(tree *dirTree) {
			err := os.Symlink("z", tree.path("a/b/link"))
			if err != nil {
				tree.t.Fatal(err)
			}
		}, pure: []string{"c", pathCD, pathCDE}, tops: []string{"c"}},
		{name: "a directory that is a symlink", spoil: func(tree *dirTree) {
			err := os.RemoveAll(tree.path(pathCD))
			if err != nil {
				tree.t.Fatal(err)
			}

			err = os.Symlink("../a/b", tree.path(pathCD))
			if err != nil {
				tree.t.Fatal(err)
			}
		}, pure: []string{"a", pathPlus}, tops: []string{"a"}},
	}
}

// movedBehindSymlink moves the source directory rel to moved, and puts a symlink
// to it in its place. Everything below rel can still be reached by its old
// path, through the link, but not without following it.
func movedBehindSymlink(tree *dirTree, rel, moved string) {
	err := os.Rename(tree.path(rel), tree.path(moved))
	if err != nil {
		tree.t.Fatal(err)
	}

	err = os.Symlink(filepath.Join("..", moved), tree.path(rel))
	if err != nil {
		tree.t.Fatal(err)
	}
}

// intermediateSymlinkCases have a symlink in a component that isn't the last:
// the directory that a path names exists, and is clean, but only behind the link.
func intermediateSymlinkCases() []purityCase {
	return []purityCase{
		{name: "a symlink above a directory that is reached through it", spoil: func(tree *dirTree) {
			movedBehindSymlink(tree, pathCD, "moved")
		}, pure: []string{"a", pathPlus}, tops: []string{"a"}},
	}
}

func entryPurityCases() []purityCase {
	return []purityCase{
		{name: "an untracked file", spoil: func(tree *dirTree) {
			tree.write("a/untracked.log", "x\n")
		}, pure: []string{pathPlus, "c", pathCD, pathCDE}, tops: []string{pathPlus, "c"}},
		{name: "an untracked directory", spoil: func(tree *dirTree) {
			tree.write("c/d/ignored/out.o", "x\n")
		}, pure: []string{"a", pathPlus, pathCDE}, tops: []string{"a", pathCDE}},
		{name: "an empty directory", spoil: func(tree *dirTree) {
			err := os.Mkdir(tree.path("a/b/empty"), 0o750)
			if err != nil {
				tree.t.Fatal(err)
			}
		}, pure: []string{"c", pathCD, pathCDE}, tops: []string{"c"}},
		{name: "a .git entry", spoil: func(tree *dirTree) {
			tree.write("a/.git", "gitdir: elsewhere\n")
		}, pure: []string{pathPlus, "c", pathCD, pathCDE}, tops: []string{pathPlus, "c"}},
		{name: "a candidate directory without entries", spoil: func(tree *dirTree) {
			err := os.Remove(tree.path(pathABZ))
			if err != nil {
				tree.t.Fatal(err)
			}
		}, pure: []string{"c", pathCD, pathCDE}, tops: []string{"c"}},
		{name: "a candidate directory that is missing", spoil: func(tree *dirTree) {
			err := os.RemoveAll(tree.path(pathPlus))
			if err != nil {
				tree.t.Fatal(err)
			}
		}, pure: []string{"a", "c", pathCD, pathCDE}, tops: []string{"a", "c"}},
		{name: "a missing file", spoil: func(tree *dirTree) {
			err := os.Remove(tree.path("c/d/v"))
			if err != nil {
				tree.t.Fatal(err)
			}
		}, pure: allPureDirs(), tops: []string{"a", "c"}},
	}
}

func TestDirPurity(t *testing.T) {
	t.Parallel()

	for _, tcase := range slices.Concat(purityCases(), dirPurityCases(), intermediateSymlinkCases(), entryPurityCases()) {
		t.Run(tcase.name, func(t *testing.T) {
			t.Parallel()

			tree := newDirTree(t)
			tcase.spoil(tree)

			pure, tops := tree.purity()
			if !slices.Equal(pure, tcase.pure) || !slices.Equal(tops, tcase.tops) {
				t.Errorf("pure = %q, tops = %q; want pure %q, tops %q", pure, tops, tcase.pure, tcase.tops)
			}
		})
	}
}

// scanOf builds a scan result for TestCombine.
func scanOf(isReal, pure bool, subdirs ...string) dirScan {
	zero := unix.Timespec{Sec: 0, Nsec: 0}

	return dirScan{real: isReal, pure: pure, subdirs: subdirs, stamp: dirStamp{mtime: zero, ctime: zero}}
}

// TestCombine covers how purity moves up the tree: one impure subdirectory makes
// the parent impure but not its siblings, and a directory below a symlink is
// never pure.
func TestCombine(t *testing.T) {
	t.Parallel()

	scans := map[string]dirScan{
		"a":      scanOf(true, true, pathPlus, "a/c"),
		pathPlus: scanOf(true, true),
		"a/c":    scanOf(true, false),
		"d":      scanOf(true, true, "d/e"),
		"d/e":    scanOf(true, true, "d/e/f"),
		"d/e/f":  scanOf(true, true),
		"g":      scanOf(true, true),
		"h":      scanOf(true, true, "h/i"),
		"h/i":    scanOf(false, true),
		"j":      scanOf(false, true, "j/k"),
		"j/k":    scanOf(true, true),
	}

	pure, tops := combine(scans)

	// pathPlus is a top although its parent isn't pure; "j/k" is no top, because "j"
	// is a symlink that "j/k" is reached through.
	wantPure := map[string]bool{"d": true, "d/e": true, "d/e/f": true, "g": true, pathPlus: true}
	for dir := range scans {
		if pure[dir] != wantPure[dir] {
			t.Errorf("pure[%q] = %v, want %v", dir, pure[dir], wantPure[dir])
		}
	}

	if want := []string{pathPlus, "d", "g"}; !slices.Equal(tops, want) {
		t.Errorf("tops = %q, want %q", tops, want)
	}
}

// cleanFixture is a scanned source tree whose directory "a" is cloned into dst.
type cleanFixture struct {
	t       *testing.T
	tree    *dirTree
	dst     string
	cleaner cleaner
}

func newCleanFixture(t *testing.T) *cleanFixture {
	t.Helper()

	tree := newDirTree(t)
	requireClone(t, tree.root)

	src := openTestBase(t, tree.root)
	dst := t.TempDir()
	dstBase := openTestBase(t, dst)

	dstRoot, err := os.OpenRoot(dst)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = dstRoot.Close() })

	plan := newDirPlan(tree.files)
	scans := scanDirs(t.Context(), src, plan, tree.umask, seedWorkers)

	return &cleanFixture{t: t, tree: tree, dst: dst, cleaner: cleaner{
		plan: plan, scans: scans, dst: dstBase, dstRoot: dstRoot, umask: tree.umask,
		stat: func(dir string) (dirStamp, error) { return statDir(src, dir) },
	}}
}

// cloneA clones the source's directory "a" into dst, as the directory pass does.
func (fix *cleanFixture) cloneA() {
	fix.t.Helper()

	err := reflink.CloneDir(openDir(fix.t, fix.tree.root), openDir(fix.t, fix.dst), "a")
	if err != nil {
		fix.t.Fatal(err)
	}
}

func (fix *cleanFixture) cleanA() ([]string, int, error) {
	fix.t.Helper()

	return fix.cleaner.cleanTop(fix.t.Context(), "a")
}

func (fix *cleanFixture) existsInClone(rel string) bool {
	_, err := os.Lstat(filepath.Join(fix.dst, rel))

	return err == nil
}

func TestCleanTopSkipsUnchangedDirectories(t *testing.T) {
	t.Parallel()

	fix := newCleanFixture(t)
	fix.cloneA()

	// Nothing happens to the source, so nothing in the clone is looked at, even
	// an entry that shouldn't be there.
	writeFile(t, filepath.Join(fix.dst, "a/b/planted"), "x")

	kept, listed, err := fix.cleanA()
	if err != nil {
		t.Fatal(err)
	}

	if listed != 0 {
		t.Errorf("listed %d directories, want none for unchanged ones", listed)
	}

	if want := []string{pathABZ, pathAX, pathAY}; !slices.Equal(slices.Sorted(slices.Values(kept)), want) {
		t.Errorf("kept = %q, want %q", kept, want)
	}

	if !fix.existsInClone("a/b/planted") {
		t.Error("an unchanged directory was listed")
	}
}

// TestCleanTopRemovesWhatTheSourceGained covers the injection: after the scan,
// the source gets a file, a symlink, a directory and a FIFO, and the clone has
// them.
func TestCleanTopRemovesWhatTheSourceGained(t *testing.T) {
	t.Parallel()

	fix := newCleanFixture(t)
	root := fix.tree.root

	writeFile(t, filepath.Join(root, "a/new.txt"), "new")

	err := os.Symlink("x", filepath.Join(root, "a/link"))
	if err != nil {
		t.Fatal(err)
	}

	fix.tree.write("a/newdir/inner.txt", "inner")

	// clonefile copies a FIFO as it copies a file.
	err = unix.Mkfifo(filepath.Join(root, "a/fifo"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	fix.cloneA()

	kept, listed, err := fix.cleanA()
	if err != nil {
		t.Fatal(err)
	}

	for _, rel := range []string{"a/new.txt", "a/link", "a/newdir", "a/fifo"} {
		if fix.existsInClone(rel) {
			t.Errorf("%s stays in the clone", rel)
		}
	}

	// Only "a" changed. pathPlus kept its stamp.
	if listed != 1 {
		t.Errorf("listed %d directories, want 1", listed)
	}

	if want := []string{pathABZ, pathAX, pathAY}; !slices.Equal(slices.Sorted(slices.Values(kept)), want) {
		t.Errorf("kept = %q, want %q", kept, want)
	}
}

func TestCleanTopListsWhenAStatFails(t *testing.T) {
	t.Parallel()

	for _, tcase := range []struct {
		name   string
		failed func(dir string) bool
		listed int
	}{
		{name: "one directory", failed: func(dir string) bool { return dir == pathPlus }, listed: 1},
		{name: "every directory: the full pass", failed: func(string) bool { return true }, listed: 2},
	} {
		t.Run(tcase.name, func(t *testing.T) {
			t.Parallel()

			fix := newCleanFixture(t)
			fix.cloneA()
			writeFile(t, filepath.Join(fix.dst, "a/b/planted"), "x")
			writeFile(t, filepath.Join(fix.dst, "a/planted"), "x")

			stat := fix.cleaner.stat
			fix.cleaner.stat = func(dir string) (dirStamp, error) {
				if tcase.failed(dir) {
					return dirStamp{}, errCanceled
				}

				return stat(dir)
			}

			_, listed, err := fix.cleanA()
			if err != nil {
				t.Fatal(err)
			}

			if listed != tcase.listed {
				t.Errorf("listed %d directories, want %d", listed, tcase.listed)
			}

			if fix.existsInClone("a/b/planted") {
				t.Error("a/b was not cleaned although its stat failed")
			}

			if fix.existsInClone("a/planted") != (tcase.listed == 1) {
				t.Errorf("a/planted exists = %v after listing %d directories", fix.existsInClone("a/planted"), tcase.listed)
			}
		})
	}
}

// checkCase spoils the clone of "a" and says what cleanTop must do about it. A
// clone's files are checked when they are recorded, not here.
type checkCase struct {
	name      string
	spoil     func(fix *cleanFixture)
	untrusted bool
	gone      string
}

func check(name, gone string, untrusted bool, spoil func(fix *cleanFixture)) checkCase {
	return checkCase{name: name, spoil: spoil, untrusted: untrusted, gone: gone}
}

func checkCases() []checkCase {
	remove := func(rel string) func(fix *cleanFixture) {
		return func(fix *cleanFixture) {
			err := os.RemoveAll(filepath.Join(fix.dst, rel))
			if err != nil {
				fix.t.Fatal(err)
			}
		}
	}

	return []checkCase{
		check("a directory with another mode", "", true, func(fix *cleanFixture) {
			chmod(fix.t, filepath.Join(fix.dst, pathPlus), 0o700)
		}),
		check("a directory with a BSD flag", "", true, func(fix *cleanFixture) {
			setFlag(fix.t, filepath.Join(fix.dst, "a"))
		}),
		check("a directory with an extended attribute", "", true, func(fix *cleanFixture) {
			setxattr(fix.t, filepath.Join(fix.dst, pathPlus), "com.example.extra")
		}),
		check("a directory that the source lost", pathABZ, false, remove(pathPlus)),
	}
}

func TestCleanTopChecksTheClone(t *testing.T) {
	t.Parallel()

	for _, tcase := range checkCases() {
		t.Run(tcase.name, func(t *testing.T) {
			t.Parallel()

			fix := newCleanFixture(t)
			fix.cloneA()
			tcase.spoil(fix)

			kept, _, err := fix.cleanA()
			if errors.Is(err, errUntrusted) != tcase.untrusted {
				t.Fatalf("cleanTop error = %v, want untrusted = %v", err, tcase.untrusted)
			}

			if tcase.gone != "" && (slices.Contains(kept, tcase.gone) || fix.existsInClone(tcase.gone)) {
				t.Errorf("%s stays: kept %q", tcase.gone, kept)
			}
		})
	}
}

// TestCleanDirRefusesASymlinkAbove covers an intermediate component: the clone of
// "a" is moved away and a symlink to it put in its place, so "a/b" is a real
// directory behind a link. Opening it by its name must not follow the link.
func TestCleanDirRefusesASymlinkAbove(t *testing.T) {
	t.Parallel()

	fix := newCleanFixture(t)
	fix.cloneA()

	err := os.Rename(filepath.Join(fix.dst, "a"), filepath.Join(fix.dst, "moved"))
	if err != nil {
		t.Fatal(err)
	}

	err = os.Symlink("moved", filepath.Join(fix.dst, "a"))
	if err != nil {
		t.Fatal(err)
	}

	_, _, err = fix.cleaner.cleanDir(pathPlus)
	if !errors.Is(err, errUntrusted) || !errors.Is(err, unix.ELOOP) {
		t.Errorf("cleanDir(%s) error = %v, want untrusted, from ELOOP", pathPlus, err)
	}
}

// openDirCase is a call of base.openDir and the error it must return.
type openDirCase struct {
	name string
	rel  string
	want error
}

func openDirCases() []openDirCase {
	return []openDirCase{
		{name: "the base itself", rel: ".", want: nil},
		{name: "a directory", rel: "real", want: nil},
		{name: "a nested directory", rel: "real/sub", want: nil},
		{name: "a missing directory", rel: "missing", want: unix.ENOENT},
		{name: "a file", rel: "file", want: unix.ENOTDIR},
		{name: "a symlink to a directory", rel: fileLink, want: unix.ELOOP},
		{name: "a symlink in the middle", rel: fileLink + "/sub", want: unix.ELOOP},
		{name: "a symlink at the end", rel: "real/inner", want: unix.ELOOP},
		{name: "a symlink to the outside", rel: "out", want: unix.ELOOP},
		{name: "a path through a symlink to the outside", rel: "out/sub", want: unix.ELOOP},
		{name: "an absolute path", rel: "/etc", want: errBadPath},
		{name: "a dot-dot component", rel: "real/../real", want: errBadPath},
		{name: "a leading dot-dot", rel: "../x", want: errBadPath},
		{name: "a dot component", rel: "real/./sub", want: errBadPath},
		{name: "an empty component", rel: "real//sub", want: errBadPath},
		{name: "a trailing slash", rel: "real/", want: errBadPath},
		{name: "an empty path", rel: "", want: errBadPath},
	}
}

// openDirTree creates the tree that openDirCases names, and returns its root.
func openDirTree(t *testing.T) string {
	t.Helper()

	root := t.TempDir()

	// A real directory outside the root, which "out" leads to by its absolute path.
	outside := t.TempDir()

	for _, dir := range []string{filepath.Join(root, "real/sub"), filepath.Join(outside, "sub")} {
		err := os.MkdirAll(dir, 0o750)
		if err != nil {
			t.Fatal(err)
		}
	}

	writeFile(t, filepath.Join(root, "file"), "x")

	for link, target := range map[string]string{fileLink: "real", "real/inner": "sub", "out": outside} {
		err := os.Symlink(target, filepath.Join(root, link))
		if err != nil {
			t.Fatal(err)
		}
	}

	return root
}

func TestBaseOpenDir(t *testing.T) {
	t.Parallel()

	opened := openTestBase(t, openDirTree(t))

	for _, tcase := range openDirCases() {
		t.Run(tcase.name, func(t *testing.T) {
			t.Parallel()

			handle, err := opened.openDir(tcase.rel)
			if handle != nil {
				_ = handle.Close()
			}

			if tcase.want == nil && err != nil || tcase.want != nil && !errors.Is(err, tcase.want) {
				t.Errorf("openDir(%q) error = %v, want %v", tcase.rel, err, tcase.want)
			}
		})
	}
}
