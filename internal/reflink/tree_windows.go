package reflink

import (
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

const (
	permBits        = 0o777
	scratchDirMode  = 0o700
	scratchFileMode = 0o600
)

// CopyTree copies the entry srcParent/srcName to dstParent/dstName: the data of
// regular files, directories and symlinks, with their permission bits and
// timestamps. Windows has no extended-attribute copy here.
//
// Every name is looked up without following a symlink at the leaf, so a
// symlink is recreated and never followed, and nothing existing is
// overwritten: the destination must not exist. On error, a partial tree can
// remain at dstName, and the caller removes it. A source that is neither a
// regular file, a directory nor a symlink fails with [ErrSpecialFile].
func CopyTree(srcParent, dstParent *os.File, srcName, dstName string) (Report, error) {
	return walkTree(srcParent, dstParent, srcName, dstName, false)
}

// CloneTree writes the entry srcParent/srcName to dstParent/dstName, which
// must not exist. Windows has no clone of a whole tree, so it walks the
// entry: directories are created, regular files are cloned with
// FSCTL_DUPLICATE_EXTENTS_TO_FILE, and symlinks are recreated with the same
// target, never followed. It never copies a whole file's data: on a volume
// without block cloning it fails with an error that [IsUnsupported]
// recognizes, and the caller removes the partial tree.
func CloneTree(srcParent, dstParent *os.File, srcName, dstName string) (Report, error) {
	return walkTree(srcParent, dstParent, srcName, dstName, true)
}

func walkTree(srcParent, dstParent *os.File, srcName, dstName string, clone bool) (Report, error) {
	err := checkName(srcName)
	if err != nil {
		return emptyReport(), err
	}

	err = checkName(dstName)
	if err != nil {
		return emptyReport(), err
	}

	walk := winWalker{clone: clone, report: emptyReport()}
	err = walk.node(srcParent.Name(), dstParent.Name(), srcName, dstName, srcName)
	if err != nil {
		return walk.report, err
	}

	for _, skipped := range walk.report.Skipped {
		if skipped == srcName {
			return emptyReport(), fmt.Errorf("%w: %q", ErrSpecialFile, srcName)
		}
	}

	return walk.report, nil
}

type winWalker struct {
	clone  bool
	report Report
}

func (w *winWalker) node(srcDir, dstDir, name, dstName, rel string) error {
	srcPath := filepath.Join(srcDir, name)

	info, err := os.Lstat(srcPath)
	if err != nil {
		return fmt.Errorf("reflink: stat %q: %w", rel, err)
	}

	mode := info.Mode()
	switch {
	case mode.IsDir():
		return w.dir(srcDir, dstDir, info, name, dstName, rel)
	case mode.IsRegular():
		return w.file(srcDir, dstDir, info, name, dstName, rel)
	case mode&os.ModeSymlink != 0:
		return w.symlink(srcDir, dstDir, info, name, dstName, rel)
	default:
		w.report.Skipped = append(w.report.Skipped, rel)
		return nil
	}
}

func (w *winWalker) dir(srcDir, dstDir string, info fs.FileInfo, name, dstName, rel string) error {
	srcPath := filepath.Join(srcDir, name)
	dstPath := filepath.Join(dstDir, dstName)

	err := os.Mkdir(dstPath, scratchDirMode)
	if err != nil {
		return fmt.Errorf("reflink: mkdir %q: %w", rel, err)
	}

	entries, err := os.ReadDir(srcPath)
	if err != nil {
		return fmt.Errorf("reflink: list %q: %w", rel, err)
	}

	for _, entry := range entries {
		child := entry.Name()
		err = w.node(srcPath, dstPath, child, child, rel+"/"+child)
		if err != nil {
			return err
		}
	}

	err = os.Chmod(dstPath, info.Mode().Perm()&permBits)
	if err != nil {
		// Windows may refuse some mode bits; leave the directory as created.
		err = nil
	}

	return setTimesPath(dstPath, info.ModTime())
}

func (w *winWalker) file(srcDir, dstDir string, info fs.FileInfo, name, dstName, rel string) error {
	srcPath := filepath.Join(srcDir, name)
	dstPath := filepath.Join(dstDir, dstName)

	src, err := os.Open(srcPath) //nolint:gosec // path under the caller's directory
	if err != nil {
		return fmt.Errorf("reflink: open %q: %w", rel, err)
	}
	defer src.Close()

	srcInfo, err := src.Stat()
	if err != nil {
		return fmt.Errorf("reflink: stat %q: %w", rel, err)
	}
	if !srcInfo.Mode().IsRegular() {
		w.report.Skipped = append(w.report.Skipped, rel)
		return nil
	}

	if w.clone {
		dstDirFile, err := os.Open(dstDir) //nolint:gosec // destination directory
		if err != nil {
			return fmt.Errorf("reflink: open the copy dir of %q: %w", rel, err)
		}
		defer dstDirFile.Close()

		err = CloneFile(src, dstDirFile, dstName, scratchFileMode)
		if err != nil {
			return err
		}

		return nil
	}

	dst, err := os.OpenFile(dstPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, scratchFileMode) //nolint:gosec // exclusive create
	if err != nil {
		return fmt.Errorf("reflink: create the copy of %q: %w", rel, err)
	}

	n, copyErr := io.Copy(dst, src)
	w.report.Bytes += n

	closeErr := dst.Close()
	if copyErr != nil {
		_ = os.Remove(dstPath)
		return fmt.Errorf("reflink: copy %q: %w", rel, copyErr)
	}
	if closeErr != nil {
		return fmt.Errorf("reflink: close the copy of %q: %w", rel, closeErr)
	}

	_ = os.Chmod(dstPath, info.Mode().Perm()&permBits)

	return setTimesPath(dstPath, info.ModTime())
}

func (w *winWalker) symlink(srcDir, dstDir string, info fs.FileInfo, name, dstName, rel string) error {
	srcPath := filepath.Join(srcDir, name)
	dstPath := filepath.Join(dstDir, dstName)

	target, err := os.Readlink(srcPath)
	if err != nil {
		return fmt.Errorf("reflink: read link %q: %w", rel, err)
	}

	err = os.Symlink(target, dstPath)
	if err != nil {
		return fmt.Errorf("reflink: symlink %q: %w", rel, err)
	}

	return setTimesPath(dstPath, info.ModTime())
}

func setTimesPath(path string, mtime time.Time) error {
	err := os.Chtimes(path, mtime, mtime)
	if err != nil {
		return fmt.Errorf("reflink: set the times of the copy of %q: %w", path, err)
	}

	return nil
}
