package main

import (
	"context"
	"fmt"
	"os"
	"path"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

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

	src := openCheckoutFile(srcDir, name, file.checkSize(), want)
	if src == nil {
		return false, nil
	}

	defer func() { _ = src.Close() }()

	if file.crlfForm && !largerThan(src, file.size) {
		return false, nil
	}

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

	return keepClone(dstDir, name, file.checkSize(), want)
}

// largerThan reports whether the open file src is larger than size bytes. The CRLF
// form of a blob with an LF is larger than the blob by one byte per LF, so a source
// that isn't can't pass crlfFormOK, and it need not be cloned.
func largerThan(src *os.File, size int64) bool {
	info, err := src.Stat()

	return err == nil && info.Size() > size
}
