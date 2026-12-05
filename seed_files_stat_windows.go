package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
)

// openCheckoutFile opens the file name in dir if it looks like the file that
// git's checkout would leave. On Windows there is no O_NOFOLLOW openat; the
// opener already confined the directory through [os.Root].
func openCheckoutFile(dir *os.File, name string, size int64, want os.FileMode) *os.File {
	file, err := os.Open(filepath.Join(dir.Name(), name)) //nolint:gosec // under caller's directory
	if err != nil {
		return nil
	}

	info, err := file.Stat()
	if err != nil || !isCheckoutInfo(info, size, want) {
		_ = file.Close()
		return nil
	}

	return file
}

func isCheckoutInfo(info os.FileInfo, size int64, _ os.FileMode) bool {
	if info == nil || !info.Mode().IsRegular() {
		return false
	}
	// size < 0 means "ignore size" (line-ending conversion makes the working
	// tree larger than the blob).
	if size >= 0 && info.Size() != size {
		return false
	}
	return true
}

// removeMismatchedClones removes every file of files from the new worktree that
// isn't the file git's checkout would create, and returns the paths it removed. A
// CRLF-form clone goes whatever it holds, as on unix: see the unix version for why.
func (s *seeder) removeMismatchedClones(ctx context.Context, files []seedFile) ([]string, error) {
	if len(files) == 0 {
		return nil, nil
	}

	dirs, err := newOpener(s.dst.dir)
	if err != nil {
		return nil, err
	}
	defer dirs.close()

	var removed []string

	for _, work := range groupByDir(files) {
		if ctx.Err() != nil {
			return removed, fmt.Errorf("seeding canceled: %w", context.Cause(ctx))
		}

		gone, err := removeMismatchedBatch(dirs, work, s.umask)

		removed = append(removed, gone...)
		if err != nil {
			return removed, err
		}
	}

	return removed, nil
}

// removeMismatchedBatch removes every file of one directory's batch that isn't
// the file git's checkout would create, and returns the paths it removed.
func removeMismatchedBatch(dirs dirOpener, work batch, umask os.FileMode) ([]string, error) {
	dir, err := dirs.openDir(work.dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}

		return nil, err
	}

	defer func() { _ = dir.Close() }()

	var removed []string

	for _, file := range work.files {
		name := path.Base(file.path)
		p := filepath.Join(dir.Name(), name)

		info, err := os.Lstat(p)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}

		if err != nil {
			return removed, fmt.Errorf("stat %s: %w", file.path, err)
		}

		if !file.crlfForm && isCheckoutInfo(info, file.size, file.perm()&^umask) {
			continue
		}

		err = os.Remove(p)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return removed, fmt.Errorf("remove mismatched %s: %w", file.path, err)
		}

		removed = append(removed, file.path)
	}

	return removed, nil
}

func keepClone(dir *os.File, name string, size int64, want os.FileMode) (bool, error) {
	p := filepath.Join(dir.Name(), name)
	info, err := os.Lstat(p)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("stat clone %s: %w", name, err)
	}
	if isCheckoutInfo(info, size, want) {
		return true, nil
	}
	if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, fmt.Errorf("remove bad clone %s: %w", name, err)
	}
	return false, nil
}
