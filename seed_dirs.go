//go:build darwin

package main

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"golang.org/x/sys/unix" //nolint:depguard // x/sys is a declared dependency; it reads directory metadata.

	"go.dw1.io/git-coworktree/internal/reflink" //nolint:depguard // the module's own clone primitive; depguard's default list denies every non-stdlib import.
)

// The directory pass clones a "pure" directory, one that holds nothing but files
// that seeding would clone and directories like it, with one clonefileat call
// instead of one call per file. It runs in four steps: scan the source, combine
// the results into the largest pure directories ("tops"), clone each top, and
// clean up the clone. Files that no top covers go to the per-file pass.

// errUntrusted marks a clone that can't be kept: it holds something that the
// checks can't account for.
var (
	errUntrusted = errors.New("the directory clone can't be trusted")
	errBadPath   = errors.New("not a path below the worktree")
)

// base is the root directory of a worktree, open for the whole pass. The pass
// opens many directories, and each one resolves with a single openat call
// relative to base: opening them through an [os.Root] resolves one component
// per call, which for a deep tree costs several times the depth in system calls
// per directory.
//
// O_NOFOLLOW_ANY makes the call fail with ELOOP if any component of the path,
// the last one included, is a symlink. So a directory that was opened is the
// directory with that name below base, and not somewhere that a symlink leads
// to, and the check and the open can't be separated by a swap. A path that
// couldn't leave base without a symlink or ".." can't leave it.
type base struct {
	file *os.File
	fd   int
}

// openBase opens the worktree whose root is dir.
func openBase(dir string) (*base, error) {
	file, err := os.Open(dir) //nolint:gosec // The worktree's root, from git.
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", dir, err)
	}

	return &base{file: file, fd: int(file.Fd())}, nil
}

// close releases base. The files it opened stay valid.
func (b *base) close() {
	_ = b.file.Close()
}

// openDir opens the directory rel, a slash-separated path below base or "." for
// base itself. The caller closes the file. It fails with ELOOP for a symlink
// anywhere in rel, ENOTDIR for a file, and ENOENT if there is nothing.
func (b *base) openDir(rel string) (*os.File, error) {
	if !belowBase(rel) {
		return nil, fmt.Errorf("%w: %q", errBadPath, rel)
	}

	const flags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW_ANY | unix.O_CLOEXEC

	fd, err := unix.Openat(b.fd, rel, flags, 0)
	if err != nil {
		return nil, &os.PathError{Op: "openat", Path: rel, Err: err}
	}

	return os.NewFile(uintptr(fd), rel), nil
}

// belowBase reports whether rel names a place below base by components alone:
// it is "." or relative, and has no empty, "." or ".." component.
func belowBase(rel string) bool {
	if rel == "." {
		return true
	}

	if rel == "" || path.IsAbs(rel) {
		return false
	}

	for part := range strings.SplitSeq(rel, "/") {
		if part == "" || part == "." || part == ".." {
			return false
		}
	}

	return true
}

// dirStamp is the modification and status change time of a directory. Every
// addition, removal and rename of an entry changes both (POSIX), so equal
// stamps mean that the entries are the same.
type dirStamp struct {
	mtime unix.Timespec
	ctime unix.Timespec
}

// dirScan is what the scan learned about one candidate directory.
type dirScan struct {
	// real is true if the directory is a directory and not a symlink to one.
	real bool
	// pure is true if the directory itself qualifies, whatever its
	// subdirectories are: it has entries, and each is an eligible file that
	// passes the checks or a candidate directory. Its own metadata, and its
	// files' size, mode and flags, must be what git would create.
	pure bool
	// subdirs are the candidate subdirectories among a pure directory's entries.
	subdirs []string
	// stamp is the directory's times from before its entries were read, so that
	// any change after the stat shows up in a later comparison.
	stamp dirStamp
}

// dirPlan indexes the eligible files by what the directory pass asks about them.
type dirPlan struct {
	byPath map[string]seedFile
	byDir  map[string][]seedFile
	// dirs are the candidate directories, the ancestors of eligible files below
	// the worktree root, sorted.
	dirs []string
}

func newDirPlan(files []seedFile) dirPlan {
	plan := dirPlan{
		byPath: make(map[string]seedFile, len(files)),
		byDir:  map[string][]seedFile{},
		dirs:   nil,
	}
	seen := map[string]bool{}

	for _, file := range files {
		plan.byPath[file.path] = file

		dir := path.Dir(file.path)
		plan.byDir[dir] = append(plan.byDir[dir], file)

		for ; dir != "." && !seen[dir]; dir = path.Dir(dir) {
			seen[dir] = true

			plan.dirs = append(plan.dirs, dir)
		}
	}

	slices.Sort(plan.dirs)

	return plan
}

// scanDirs reads every candidate directory of the source with workers goroutines
// and says which are locally pure. It never descends into anything that isn't a
// candidate directory. A canceled ctx leaves the directories it didn't reach
// impure.
func scanDirs(ctx context.Context, src *base, plan dirPlan, umask os.FileMode, workers int) map[string]dirScan {
	results := make([]dirScan, len(plan.dirs))
	jobs := make(chan int)

	var pool sync.WaitGroup

	for range workers {
		pool.Go(func() {
			for i := range jobs {
				results[i] = scanDir(ctx, src, plan, umask, plan.dirs[i])
			}
		})
	}

	for i := range plan.dirs {
		if ctx.Err() != nil {
			break
		}

		jobs <- i
	}

	close(jobs)
	pool.Wait()

	scans := make(map[string]dirScan, len(plan.dirs))
	for i, dir := range plan.dirs {
		scans[dir] = results[i]
	}

	return scans
}

// scanDir reads one candidate directory.
func scanDir(ctx context.Context, src *base, plan dirPlan, umask os.FileMode, dir string) dirScan {
	var scan dirScan

	if ctx.Err() != nil {
		return scan
	}

	// One call checks that the directory is real, as far up as the root.
	handle, err := src.openDir(dir)
	if err != nil {
		return scan
	}

	scan.real = true

	defer func() { _ = handle.Close() }()

	handleFD := int(handle.Fd())

	var stat unix.Stat_t

	// Before the entries are read: a change from here on makes the stamp differ.
	err = unix.Fstat(handleFD, &stat)
	if err != nil {
		return scan
	}

	scan.stamp = dirStamp{mtime: stat.Mtim, ctime: stat.Ctim}

	if !matchesDir(&stat, permDir&^umask) || !xattrsCloneSafe(handleFD) {
		return scan
	}

	entries, err := handle.ReadDir(-1)
	if err != nil || len(entries) == 0 {
		return scan
	}

	scan.subdirs, scan.pure = entriesPure(handle, entries, dir, plan, umask)

	return scan
}

// entriesPure checks the entries of dir, an open directory, and returns its
// candidate subdirectories. The first entry that disqualifies the directory ends
// the check: the rest isn't read or examined, and the per-file pass checks those
// files again.
//
// A file is checked by its stat alone: type, size, mode and BSD flags. Its
// extended attributes are checked on the clone, when the clone is recorded
// (verifyFile, or removeMismatchedClones before git's refresh), because reading
// them here would cost an open and a close per file. Flags can't wait: a clone
// copies them, and "reset --hard" can't replace a clone that has UF_IMMUTABLE.
func entriesPure(handle *os.File, entries []os.DirEntry, dir string, plan dirPlan, umask os.FileMode) ([]string, bool) {
	handleFD := int(handle.Fd())

	var subdirs []string

	for _, entry := range entries {
		full := path.Join(dir, entry.Name())

		switch {
		case entry.IsDir():
			// A directory that isn't a candidate holds something that no
			// eligible file accounts for, such as untracked files.
			if !plan.isCandidate(full) {
				return nil, false
			}

			subdirs = append(subdirs, full)
		case entry.Type().IsRegular():
			file, ok := plan.byPath[full]
			if !ok || !statMatches(handleFD, entry.Name(), file.checkSize(), file.perm()&^umask) {
				return nil, false
			}
		default:
			return nil, false
		}
	}

	return subdirs, true
}

// statMatches reports whether the entry name of the directory dirFD, without
// following a symlink, is a regular file of size bytes whose mode and flags are
// what git's checkout gives it.
func statMatches(dirFD int, name string, size int64, want os.FileMode) bool {
	var stat unix.Stat_t

	err := unix.Fstatat(dirFD, name, &stat, unix.AT_SYMLINK_NOFOLLOW)

	return err == nil && matchesCheckout(&stat, size, want)
}

// isCandidate reports whether dir is a candidate directory.
func (plan dirPlan) isCandidate(dir string) bool {
	_, found := slices.BinarySearch(plan.dirs, dir)

	return found
}

// matchesDir reports whether stat describes the directory that git creates: with
// exactly the permission bits want, no setuid, setgid or sticky bit, and no BSD
// flags. A clone copies all of these from the source directory.
func matchesDir(stat *unix.Stat_t, want os.FileMode) bool {
	mode := modeBits(stat.Mode)

	return mode&unix.S_IFMT == unix.S_IFDIR && mode&0o7777 == uint32(want) && !hasBSDFlags(stat)
}

// combine finds the pure directories, from the deepest up: a directory is pure
// if the scan found it locally pure, it and every directory above it is a real
// directory, and all its subdirectories are pure. The worktree root is never
// scanned, so it is never pure. The tops are the pure directories whose parent
// isn't pure, the ones to clone.
func combine(scans map[string]dirScan) (map[string]bool, []string) {
	// Parents sort before their children.
	dirs := slices.Sorted(maps.Keys(scans))
	chain := realChains(dirs, scans)
	pure := make(map[string]bool, len(dirs))

	for _, dir := range slices.Backward(dirs) {
		pure[dir] = chain[dir] && scans[dir].pure && allPure(pure, scans[dir].subdirs)
	}

	var tops []string

	for _, dir := range dirs {
		if pure[dir] && !pure[path.Dir(dir)] {
			tops = append(tops, dir)
		}
	}

	return pure, tops
}

// realChains says which of dirs, parents first, are real directories below real
// directories only. A path through a symlink leads somewhere else than its name
// says.
func realChains(dirs []string, scans map[string]dirScan) map[string]bool {
	chain := make(map[string]bool, len(dirs))

	for _, dir := range dirs {
		parent := path.Dir(dir)
		chain[dir] = scans[dir].real && (parent == "." || chain[parent])
	}

	return chain
}

func allPure(pure map[string]bool, dirs []string) bool {
	return !slices.ContainsFunc(dirs, func(dir string) bool { return !pure[dir] })
}

// cleaner checks the clone of a top against what the scan saw.
type cleaner struct {
	plan    dirPlan
	scans   map[string]dirScan
	dst     *base
	dstRoot *os.Root
	umask   os.FileMode
	// stat reads a source directory's stamp again. Tests replace it.
	stat func(dir string) (dirStamp, error)
}

// cleanTop checks the clone of top and of every directory below it, and returns
// the eligible files of those directories, and how many directories it had to
// list. An error that wraps errUntrusted means the caller must remove the whole
// clone.
//
// A source directory whose stamp is the same as at the scan has had nothing
// added, removed or renamed, so its clone holds what the scan allowed, and
// listing it is skipped. If the stamp differs or can't be read, the clone is
// listed and everything that no eligible file or pure directory accounts for is
// removed: a file or directory that appeared in the source after the scan, and
// the symlinks that clonefile copies as symlinks.
//
// Every directory is checked again on the clone: the source can change between
// the scan and the clone, and a clone copies a directory's mode, flags and
// extended attributes. The files aren't checked here. Each is checked on the
// clone when it is recorded, by verifyFile or by removeMismatchedClones, which
// also covers a file that the source lost after the scan or replaced with
// another.
func (cl cleaner) cleanTop(ctx context.Context, top string) ([]string, int, error) {
	var (
		kept   []string
		listed int
	)

	stack := []string{top}

	for len(stack) > 0 {
		if ctx.Err() != nil {
			return nil, listed, fmt.Errorf("seeding canceled: %w", context.Cause(ctx))
		}

		dir := stack[len(stack)-1]
		stack = stack[:len(stack)-1]

		files, wasListed, err := cl.cleanDir(dir)
		if err != nil {
			return nil, listed, err
		}

		kept = append(kept, files...)

		if wasListed {
			listed++
		}

		stack = append(stack, cl.scans[dir].subdirs...)
	}

	return kept, listed, nil
}

// cleanDir checks the clone of one directory, and returns its eligible files and
// whether it listed the directory.
func (cl cleaner) cleanDir(dir string) ([]string, bool, error) {
	handle, err := cl.openClone(dir)
	if errors.Is(err, os.ErrNotExist) {
		// The source lost the directory after the scan, so the clone never had it.
		return nil, false, nil
	}

	if err != nil {
		return nil, false, fmt.Errorf("%w: %w", errUntrusted, err)
	}

	defer func() { _ = handle.Close() }()

	var stat unix.Stat_t

	err = unix.Fstat(int(handle.Fd()), &stat)
	if err != nil {
		return nil, false, fmt.Errorf("%w: stat %s: %w", errUntrusted, dir, err)
	}

	if !matchesDir(&stat, permDir&^cl.umask) {
		return nil, false, fmt.Errorf("%w: directory %s has other mode or flags than git gives", errUntrusted, dir)
	}

	if !xattrsCloneSafe(int(handle.Fd())) {
		return nil, false, fmt.Errorf("%w: directory %s has extended attributes that git doesn't give", errUntrusted, dir)
	}

	now, statErr := cl.stat(dir)
	changed := statErr != nil || now != cl.scans[dir].stamp

	if changed {
		err = cl.removeUnexpected(handle, dir)
		if err != nil {
			return nil, true, err
		}
	}

	files := make([]string, 0, len(cl.plan.byDir[dir]))
	for _, file := range cl.plan.byDir[dir] {
		files = append(files, file.path)
	}

	return files, changed, nil
}

// openClone opens the clone of the source directory dir, which must be a real
// directory. The source can swap a directory for a symlink after the scan, and
// clonefile then copies the symlink: following it would lead to wherever it
// points inside the new worktree, and the cleanup would remove what it finds
// there. openDir refuses a symlink in any component.
func (cl cleaner) openClone(dir string) (*os.File, error) {
	return cl.dst.openDir(dir)
}

// removeUnexpected lists the clone of dir, handle, and removes every entry that
// the scan doesn't account for: an eligible regular file, or a subdirectory
// that is part of the same top.
func (cl cleaner) removeUnexpected(handle *os.File, dir string) error {
	entries, err := handle.ReadDir(-1)
	if err != nil {
		return fmt.Errorf("%w: list %s: %w", errUntrusted, dir, err)
	}

	for _, entry := range entries {
		full := path.Join(dir, entry.Name())
		if cl.expected(dir, full, entry) {
			continue
		}

		if entry.IsDir() {
			err = cl.dstRoot.RemoveAll(full)
		} else {
			err = unix.Unlinkat(int(handle.Fd()), entry.Name(), 0)
		}

		if err != nil {
			return fmt.Errorf("%w: remove %s: %w", errUntrusted, full, err)
		}
	}

	return nil
}

// expected reports whether the entry full of dir is something the scan accounted
// for.
func (cl cleaner) expected(dir, full string, entry os.DirEntry) bool {
	if entry.IsDir() {
		return slices.Contains(cl.scans[dir].subdirs, full)
	}

	_, eligible := cl.plan.byPath[full]

	return eligible && entry.Type().IsRegular()
}

// statDir reads the stamp of the source directory dir.
func statDir(src *base, dir string) (dirStamp, error) {
	handle, err := src.openDir(dir)
	if err != nil {
		return dirStamp{}, fmt.Errorf("open %s: %w", dir, err)
	}

	defer func() { _ = handle.Close() }()

	var stat unix.Stat_t

	err = unix.Fstat(int(handle.Fd()), &stat)
	if err != nil {
		return dirStamp{}, fmt.Errorf("stat %s: %w", dir, err)
	}

	return dirStamp{mtime: stat.Mtim, ctime: stat.Ctim}, nil
}

// topRun is one pass of the workers over the tops.
type topRun struct {
	clone    cloneDirFunc
	src      *base
	dst      *base
	dstRoot  *os.Root
	cleaner  cleaner
	probed   *atomic.Bool
	stopper  stopper
	noDirs   atomic.Bool
	mu       sync.Mutex
	kept     []string
	keptTops map[string]bool
}

// cloneTops clones the tops, the largest pure directories of the source, and
// returns the eligible files of the tops it kept, sorted, and the files that no
// clone covers: the per-file pass handles those. Each file of a kept top is
// checked on its clone when it is recorded.
//
// A top that can't be cloned or kept is removed and its files stay in the
// second list. If the first clone that is tried fails as "unsupported", the
// directory pass ends and the per-file pass makes the probe itself: a source
// that changed can fail a directory clone for a reason that says nothing about
// the file system.
func (s *seeder) cloneTops(ctx context.Context, files []seedFile, probed *atomic.Bool) ([]string, []seedFile, error) {
	src, err := openBase(s.src.root)
	if err != nil {
		return nil, nil, fmt.Errorf("open the source worktree: %w", err)
	}

	defer src.close()

	dst, err := openBase(s.dst.dir)
	if err != nil {
		return nil, nil, fmt.Errorf("open the new worktree: %w", err)
	}

	defer dst.close()

	// Creating and removing directories stays with os.Root: it is rare per top.
	dstRoot, err := os.OpenRoot(s.dst.dir)
	if err != nil {
		return nil, nil, fmt.Errorf("open the new worktree: %w", err)
	}

	defer func() { _ = dstRoot.Close() }()

	plan := newDirPlan(files)
	scans := scanDirs(ctx, src, plan, s.umask, s.workers)
	_, tops := combine(scans)

	if ctx.Err() != nil {
		return nil, files, fmt.Errorf("seeding canceled: %w", context.Cause(ctx))
	}

	run := &topRun{
		clone: s.cloneDir, src: src, dst: dst, dstRoot: dstRoot, probed: probed,
		cleaner: cleaner{
			plan: plan, scans: scans, dst: dst, dstRoot: dstRoot, umask: s.umask,
			stat: func(dir string) (dirStamp, error) { return statDir(src, dir) },
		},
		stopper: stopper{once: sync.Once{}, err: nil, stopped: atomic.Bool{}},
		noDirs:  atomic.Bool{}, mu: sync.Mutex{}, kept: nil, keptTops: map[string]bool{},
	}

	err = run.cloneAll(ctx, tops, s.workers)
	slices.Sort(run.kept)

	return run.kept, withoutTops(files, run.keptTops), err
}

// cloneAll clones and cleans every top with workers goroutines. It returns after
// the last one has stopped.
func (r *topRun) cloneAll(ctx context.Context, tops []string, workers int) error {
	for _, top := range tops {
		if parent := path.Dir(top); parent != "." {
			// Serially, so that two workers never race to create the same parent.
			err := r.dstRoot.MkdirAll(parent, permDir)
			if err != nil {
				return fmt.Errorf("create directory: %w", err)
			}
		}
	}

	jobs := make(chan string)

	var pool sync.WaitGroup

	for range workers {
		pool.Go(func() {
			for top := range jobs {
				r.doTop(ctx, top)
			}
		})
	}

	for _, top := range tops {
		if r.stopper.stopped.Load() || ctx.Err() != nil {
			break
		}

		jobs <- top
	}

	close(jobs)
	pool.Wait()

	if ctx.Err() != nil {
		return fmt.Errorf("seeding canceled: %w", context.Cause(ctx))
	}

	return r.stopper.err
}

// doTop clones top, cleans the clone, and adds the eligible files of a clone
// that stays to the kept ones. A clone that can't stay is removed.
func (r *topRun) doTop(ctx context.Context, top string) {
	if ctx.Err() != nil || r.stopper.stopped.Load() || r.noDirs.Load() || !r.cloneOne(top) {
		return
	}

	kept, _, err := r.cleaner.cleanTop(ctx, top)

	switch {
	case ctx.Err() != nil:
		return
	case err == nil:
		r.mu.Lock()
		r.kept = append(r.kept, kept...)
		r.keptTops[top] = true
		r.mu.Unlock()
	case errors.Is(err, errUntrusted):
		r.remove(top)
	default:
		r.stopper.stop(err)
	}
}

// remove deletes the clone of top. If that fails, seeding must stop, because
// what is left can't be vouched for.
func (r *topRun) remove(top string) {
	err := r.dstRoot.RemoveAll(top)
	if err != nil {
		r.stopper.stop(fmt.Errorf("remove the clone of %s: %w", top, err))
	}
}

// cloneOne clones the directory top and reports whether a clone exists. Out of
// space stops seeding. Any other failure, including one the source's changes
// cause, leaves the top to the per-file pass.
func (r *topRun) cloneOne(top string) bool {
	parent := path.Dir(top)

	srcParent, err := r.src.openDir(parent)
	if err != nil {
		return false
	}

	defer func() { _ = srcParent.Close() }()

	dstParent, err := r.dst.openDir(parent)
	if err != nil {
		r.stopper.stop(fmt.Errorf("open directory: %w", err))

		return false
	}

	defer func() { _ = dstParent.Close() }()

	err = r.clone(srcParent, dstParent, path.Base(top))

	switch {
	case err == nil:
		r.probed.Store(true)

		return true
	case reflink.IsNoSpace(err):
		r.stopper.stop(fmt.Errorf("clone %s: %w", top, err))
	case reflink.IsUnsupported(err) && !r.probed.Load():
		r.noDirs.Store(true)
	}

	// A failed clone leaves nothing, but this run made the worktree, and what a
	// top would have held is the per-file pass's job either way.
	r.remove(top)

	return false
}

// withoutTops returns the files that are not inside one of the kept tops.
func withoutTops(files []seedFile, kept map[string]bool) []seedFile {
	rest := make([]seedFile, 0, len(files))

	for _, file := range files {
		if !insideTop(file.path, kept) {
			rest = append(rest, file)
		}
	}

	return rest
}

func insideTop(file string, tops map[string]bool) bool {
	for dir := path.Dir(file); dir != "."; dir = path.Dir(dir) {
		if tops[dir] {
			return true
		}
	}

	return false
}
