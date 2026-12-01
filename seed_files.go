//go:build !windows

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"golang.org/x/sys/unix" //nolint:depguard // x/sys is a declared dependency; it opens and checks files relative to a directory.

	"go.dw1.io/git-coworktree/internal/reflink" //nolint:depguard // the module's own clone primitive; depguard's default list denies every non-stdlib import.
)

// batch is the files of one directory, which a worker clones with one open
// source directory and one open destination directory.
type batch struct {
	dir   string // slash-separated, relative to the worktree root; "." for the root
	files []seedFile
}

// groupByDir groups files by directory, in the order of the directories' paths.
func groupByDir(files []seedFile) []batch {
	byDir := map[string][]seedFile{}

	for _, file := range files {
		dir := path.Dir(file.path)
		byDir[dir] = append(byDir[dir], file)
	}

	batches := make([]batch, 0, len(byDir))
	for dir, group := range byDir {
		batches = append(batches, batch{dir: dir, files: group})
	}

	slices.SortFunc(batches, func(a, b batch) int { return strings.Compare(a.dir, b.dir) })

	return batches
}

// stopper records the first error that stops seeding. Workers poll it between
// files.
type stopper struct {
	once    sync.Once
	err     error
	stopped atomic.Bool
}

func (s *stopper) stop(err error) {
	s.once.Do(func() {
		s.err = err
		s.stopped.Store(true)
	})
}

// dirOpener opens and creates the directories below the root of one worktree, and
// keeps a symlink from leading out of the root. newOpener picks the
// implementation: one call per directory where the OS can resolve a whole path
// below a directory, and [os.Root], one component at a time, elsewhere.
type dirOpener interface {
	// openDir opens the directory rel, a slash-separated path below the root,
	// or "." for the root itself. The caller closes the file.
	openDir(rel string) (*os.File, error)
	// makeDirs creates the directory of every batch, and the parents it lacks.
	// It runs serially, so that two workers never race to create the same
	// parent.
	makeDirs(ctx context.Context, batches []batch) error
	// close releases the root. The files it opened stay valid.
	close()
}

// rootOpener is a dirOpener that goes through [os.Root]. It resolves each
// component of a path with its own system calls, so a deep directory costs
// several times its depth, but it needs nothing from the kernel. It follows a
// symlink that stays inside the root.
type rootOpener struct {
	root *os.Root
}

func newRootOpener(dir string) (dirOpener, error) { //nolint:ireturn // The opener varies.
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", dir, err)
	}

	return rootOpener{root: root}, nil
}

func (o rootOpener) openDir(rel string) (*os.File, error) {
	return o.root.Open(rel) //nolint:wrapcheck // The *os.PathError names rel, as the other openers' errors do.
}

func (o rootOpener) makeDirs(ctx context.Context, batches []batch) error {
	return createDirs(ctx, batches, func(rel string) error { return o.root.MkdirAll(rel, permDir) })
}

func (o rootOpener) close() {
	_ = o.root.Close()
}

// cloneRun is one pass of the workers over the batches.
type cloneRun struct {
	clone   cloneFunc
	umask   os.FileMode
	srcDirs dirOpener
	dstDirs dirOpener
	stopper stopper

	// probed is set by the first clone that succeeds. Until then, an
	// "unsupported" error means the file system can't clone at all; afterwards
	// it's one file's problem, such as a btrfs file with NOCOW set.
	probed *atomic.Bool

	mu     sync.Mutex
	cloned []string
}

// cloneFiles clones the files with seedWorkers workers and returns the paths
// that were cloned and kept, sorted. An error from the first clone that means
// the file system can't clone wraps errNoClone. A per-file failure after that
// isn't an error: the file is left for git.
func (s *seeder) cloneFiles(ctx context.Context, files []seedFile, probed *atomic.Bool) ([]string, error) {
	if len(files) == 0 {
		return nil, nil
	}

	// Every read of the source goes through its opener, and every write to the new
	// worktree through its own, so a symlink in either tree can't lead out of it.
	srcDirs, err := newOpener(s.src.root)
	if err != nil {
		return nil, fmt.Errorf("open the source worktree: %w", err)
	}

	defer srcDirs.close()

	dstDirs, err := newOpener(s.dst.dir)
	if err != nil {
		return nil, fmt.Errorf("open the new worktree: %w", err)
	}

	defer dstDirs.close()

	return s.cloneBatches(ctx, srcDirs, dstDirs, files, probed)
}

// cloneBatches clones the files, grouped by directory, from srcDirs to dstDirs.
func (s *seeder) cloneBatches(
	ctx context.Context, srcDirs, dstDirs dirOpener, files []seedFile, probed *atomic.Bool,
) ([]string, error) {
	batches := groupByDir(files)

	err := dstDirs.makeDirs(ctx, batches)
	if err != nil {
		return nil, err
	}

	run := cloneRun{
		clone: s.clone, umask: s.umask, srcDirs: srcDirs, dstDirs: dstDirs,
		stopper: stopper{once: sync.Once{}, err: nil, stopped: atomic.Bool{}},
		probed:  probed, mu: sync.Mutex{}, cloned: nil,
	}
	jobs := make(chan batch)

	var pool sync.WaitGroup

	for range s.workers {
		pool.Go(func() {
			for work := range jobs {
				run.cloneBatch(ctx, work)
			}
		})
	}

	for _, work := range batches {
		if run.stopper.stopped.Load() || ctx.Err() != nil {
			break
		}

		jobs <- work
	}

	close(jobs)
	pool.Wait()

	slices.Sort(run.cloned)

	return run.cloned, run.stopper.err
}

// createDirs creates the directory of every batch with mkdirAll, serially. Git
// asks mkdir(2) for the same mode and lets the umask apply.
func createDirs(ctx context.Context, batches []batch, mkdirAll func(rel string) error) error {
	for _, work := range batches {
		if ctx.Err() != nil {
			return fmt.Errorf("seeding canceled: %w", context.Cause(ctx))
		}

		err := mkdirAll(work.dir)
		if err != nil {
			return fmt.Errorf("create directory: %w", err)
		}
	}

	return nil
}

// cloneBatch clones the files of one directory.
func (r *cloneRun) cloneBatch(ctx context.Context, work batch) {
	if ctx.Err() != nil {
		return
	}

	srcDir, err := r.srcDirs.openDir(work.dir)
	if err != nil {
		// The directory changed since the listing. Git writes its files.
		return
	}

	defer func() { _ = srcDir.Close() }()

	dstDir, err := r.dstDirs.openDir(work.dir)
	if err != nil {
		r.stopper.stop(fmt.Errorf("open directory: %w", err))

		return
	}

	defer func() { _ = dstDir.Close() }()

	kept := make([]string, 0, len(work.files))

	for _, file := range work.files {
		if r.stopper.stopped.Load() || ctx.Err() != nil {
			break
		}

		stays, err := r.cloneFile(srcDir, dstDir, file)
		if err != nil {
			r.stopper.stop(err)

			break
		}

		if stays {
			kept = append(kept, file.path)
		}
	}

	r.mu.Lock()
	r.cloned = append(r.cloned, kept...)
	r.mu.Unlock()
}

// cloneFile clones one file and reports whether the clone stays. It returns an
// error only for a failure that stops seeding.
func (r *cloneRun) cloneFile(srcDir, dstDir *os.File, file seedFile) (bool, error) {
	name := path.Base(file.path)
	want := file.perm() &^ r.umask

	src := openCheckoutFile(srcDir, name, file.size, want)
	if src == nil {
		return false, nil
	}

	defer func() { _ = src.Close() }()

	err := r.clone(src, dstDir, name, file.perm())

	switch {
	case err == nil:
		r.probed.Store(true)
	case reflink.IsNoSpace(err):
		return false, fmt.Errorf("clone %s: %w", file.path, err)
	case reflink.IsUnsupported(err) && !r.probed.Load():
		return false, fmt.Errorf("%w: %w", errNoClone, err)
	default:
		return false, nil
	}

	return keepClone(dstDir, name, file.size, want)
}

// openFlags opens a file to check it: the open fails on a symlink
// (O_NOFOLLOW), and O_NONBLOCK keeps it from waiting on a FIFO that replaced the
// file.
const openFlags = unix.O_RDONLY | unix.O_NOFOLLOW | unix.O_CLOEXEC | unix.O_NONBLOCK

// openCheckoutFile opens the file name in dir if it is the file that git's
// checkout would create for the blob (isCheckoutFile), and returns nil
// otherwise.
func openCheckoutFile(dir *os.File, name string, size int64, want os.FileMode) *os.File {
	fileFD, err := unix.Openat(int(dir.Fd()), name, openFlags, 0)
	if err != nil {
		return nil
	}

	if !isCheckoutFile(fileFD, size, want) {
		_ = unix.Close(fileFD)

		return nil
	}

	return os.NewFile(uintptr(fileFD), name)
}

// isCheckoutFile reports whether the open file fileFD is the file that git's
// checkout would create for a blob of size bytes: a regular file of that size
// with what git would give it in mode, BSD flags and extended attributes. A
// clone copies all of them, so a source must pass before it is cloned, and a
// clone before git's refresh records it (removeMismatchedClones).
func isCheckoutFile(fileFD int, size int64, want os.FileMode) bool {
	var stat unix.Stat_t

	return unix.Fstat(fileFD, &stat) == nil && matchesCheckout(&stat, size, want) && xattrsCloneSafe(fileFD)
}

// removeMismatchedClones removes every file of files from the new worktree that
// isn't the file git's checkout would create, with workers goroutines. It runs
// before git's refresh records the clones, because the refresh takes a file as
// up to date from its content and stat, and doesn't look at its extended
// attributes, BSD flags or permission bits other than the exec bit. A directory
// clone copies all of these from its source, and only the size, mode and flags
// were checked before it was made.
//
// It checks every eligible file, and not only the clones that seeding kept: a
// directory clone that failed its check and couldn't be removed leaves files
// behind too. A file that was never cloned is absent, which passes.
//
// An error means that a file that doesn't match may remain, so the caller must
// not run the refresh.
func (s *seeder) removeMismatchedClones(ctx context.Context, files []seedFile) error {
	dirs, err := newOpener(s.dst.dir)
	if err != nil {
		return fmt.Errorf("open the new worktree: %w", err)
	}

	defer dirs.close()

	var stop stopper

	jobs := make(chan batch)

	var pool sync.WaitGroup

	for range s.workers {
		pool.Go(func() {
			for work := range jobs {
				err := removeMismatchedBatch(dirs, work, s.umask)
				if err != nil {
					stop.stop(err)
				}
			}
		})
	}

	for _, work := range groupByDir(files) {
		if stop.stopped.Load() || ctx.Err() != nil {
			break
		}

		jobs <- work
	}

	close(jobs)
	pool.Wait()

	if ctx.Err() != nil {
		return fmt.Errorf("seeding canceled: %w", context.Cause(ctx))
	}

	return stop.err
}

// removeMismatchedBatch removes every file of one directory's batch that isn't
// the file git's checkout would create. A file that is absent needs nothing.
func removeMismatchedBatch(dirs dirOpener, work batch, umask os.FileMode) error {
	dir, err := dirs.openDir(work.dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}

	if err != nil {
		return fmt.Errorf("open directory: %w", err)
	}

	defer func() { _ = dir.Close() }()

	dirFD := int(dir.Fd())

	for _, file := range work.files {
		name := path.Base(file.path)

		fileFD, openErr := unix.Openat(dirFD, name, openFlags, 0)
		if errors.Is(openErr, unix.ENOENT) {
			continue
		}

		if openErr == nil {
			matches := isCheckoutFile(fileFD, file.size, file.perm()&^umask)
			_ = unix.Close(fileFD)

			if matches {
				continue
			}
		}

		err = unix.Unlinkat(dirFD, name, 0)
		if err != nil && !errors.Is(err, unix.ENOENT) {
			return fmt.Errorf("remove the clone of %s: %w", file.path, err)
		}
	}

	return nil
}

// keepClone checks the clone that was just made, name in dir, and removes it
// unless it matches what a checkout would create. The source can change between
// its check and the clone, and a clone with other content, size, mode or flags
// could pass git's refresh: under "text=auto eol=lf", a CRLF file whose blob has
// LF does. It reports whether the clone stays.
func keepClone(dir *os.File, name string, size int64, want os.FileMode) (bool, error) {
	dirFD := int(dir.Fd())

	var stat unix.Stat_t

	err := unix.Fstatat(dirFD, name, &stat, unix.AT_SYMLINK_NOFOLLOW)
	if err == nil && matchesCheckout(&stat, size, want) {
		return true, nil
	}

	err = unix.Unlinkat(dirFD, name, 0)
	if err != nil && !errors.Is(err, unix.ENOENT) {
		return false, fmt.Errorf("remove the clone of %s: %w", name, err)
	}

	return false, nil
}

// matchesCheckout reports whether stat describes the file that git's checkout
// creates for a blob of the given size: hasCheckoutMode, and that size.
func matchesCheckout(stat *unix.Stat_t, size int64, want os.FileMode) bool {
	return stat.Size == size && hasCheckoutMode(stat, want)
}

// hasCheckoutMode reports whether stat describes a regular file with exactly the
// permission bits want, no setuid, setgid or sticky bit, and no BSD flags, as
// git's checkout creates it.
func hasCheckoutMode(stat *unix.Stat_t, want os.FileMode) bool {
	mode := modeBits(stat.Mode)

	return mode&unix.S_IFMT == unix.S_IFREG && mode&0o7777 == uint32(want) && !hasBSDFlags(stat)
}

// modeBits widens Stat_t.Mode, whose type differs between platforms.
func modeBits[T ~uint16 | ~uint32](mode T) uint32 {
	return uint32(mode)
}
