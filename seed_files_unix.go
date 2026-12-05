//go:build darwin || linux

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"sync"

	"golang.org/x/sys/unix" //nolint:depguard // x/sys is a declared dependency; it opens and stats files relative to a directory.
)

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
// isn't the file git's checkout would create, with workers goroutines, and returns
// the paths it removed. It runs before git's refresh records the clones, because
// the refresh takes a file as up to date from its content and stat, and doesn't
// look at its extended attributes, BSD flags or permission bits other than the
// exec bit. A directory clone copies all of these from its source, and only the
// size, mode and flags were checked before it was made. A CRLF-form clone goes
// whatever it holds, since the refresh takes an LF file for the blob, and checkout
// writes the file instead.
//
// It checks every eligible file, and not only the clones that seeding kept: a
// directory clone that failed its check and couldn't be removed leaves files
// behind too. A file that was never cloned is absent, which passes.
//
// An error means that a file that doesn't match may remain, so the caller must
// not run the refresh.
func (s *seeder) removeMismatchedClones(ctx context.Context, files []seedFile) ([]string, error) {
	dirs, err := newOpener(s.dst.dir)
	if err != nil {
		return nil, fmt.Errorf("open the new worktree: %w", err)
	}

	defer dirs.close()

	var (
		stop    stopper
		mutex   sync.Mutex
		removed []string
	)

	jobs := make(chan batch)

	var pool sync.WaitGroup

	for range s.workers {
		pool.Go(func() {
			for work := range jobs {
				gone, err := removeMismatchedBatch(dirs, work, s.umask)

				mutex.Lock()

				removed = append(removed, gone...)

				mutex.Unlock()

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
		return removed, fmt.Errorf("seeding canceled: %w", context.Cause(ctx))
	}

	return removed, stop.err
}

// removeMismatchedBatch removes every file of one directory's batch that isn't
// the file git's checkout would create, and returns the paths it removed. A file
// that is absent needs nothing.
func removeMismatchedBatch(dirs dirOpener, work batch, umask os.FileMode) ([]string, error) {
	dir, err := dirs.openDir(work.dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}

	if err != nil {
		return nil, fmt.Errorf("open directory: %w", err)
	}

	defer func() { _ = dir.Close() }()

	dirFD := int(dir.Fd())

	var removed []string

	for _, file := range work.files {
		name := path.Base(file.path)

		fileFD, openErr := unix.Openat(dirFD, name, openFlags, 0)
		if errors.Is(openErr, unix.ENOENT) {
			continue
		}

		if openErr == nil {
			matches := !file.crlfForm && isCheckoutFile(fileFD, file.size, file.perm()&^umask)
			_ = unix.Close(fileFD)

			if matches {
				continue
			}
		}

		err = unix.Unlinkat(dirFD, name, 0)
		if err != nil && !errors.Is(err, unix.ENOENT) {
			return removed, fmt.Errorf("remove the clone of %s: %w", file.path, err)
		}

		removed = append(removed, file.path)
	}

	return removed, nil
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
	// size < 0 means ignore size: checkout converted line endings, so the
	// working-tree file is larger than the blob.
	if size >= 0 && stat.Size != size {
		return false
	}

	return hasCheckoutMode(stat, want)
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
