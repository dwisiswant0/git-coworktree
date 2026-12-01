package reflink

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/unix" //nolint:depguard // the only dependency for clone syscalls; the default depguard list denies every non-stdlib import
)

// Supported reports whether this build has a clone primitive. When it is
// false, every clone fails with an error that [IsUnsupported] recognizes.
const Supported = true

// CLONE_NOFOLLOW makes a symlink at the source name clone as a symlink.
// CLONE_NOOWNERCOPY gives the clone the caller's owner rather than the
// source's, which is what a file created by git would have. x/sys v0.50.0 has
// no CLONE_ACL, so ACLs come from the destination directory, as they do for
// files that git creates.
const cloneFlags = unix.CLONE_NOFOLLOW | unix.CLONE_NOOWNERCOPY

// CloneFile clones the open regular file src into dstDir as name with
// fclonefileat(2). It fails with EEXIST when name exists.
//
// The clone gets src's mode, xattrs and BSD flags, so the perm argument is
// unused. The caller must already have checked that src carries the mode git
// would create. Chmod'ing afterwards would leave a window with the wrong mode.
func CloneFile(src, dstDir *os.File, name string, _ os.FileMode) error {
	err := checkName(name)
	if err != nil {
		return err
	}

	err = withFDs(src, dstDir, func(srcFD, dirFD int) error {
		return unix.Fclonefileat(srcFD, dirFD, name, cloneFlags)
	})
	if err != nil {
		return fmt.Errorf("reflink: fclonefileat %q: %w", name, err)
	}

	return nil
}

// CloneDir clones the directory tree srcParent/name to dstParent/name with
// clonefileat(2). It fails with EEXIST when the destination exists. Symlinks
// inside the tree are cloned as symlinks.
//
// Like [CloneFile], the clone copies mode, xattrs and BSD flags of every
// entry. The caller must check beforehand what it can't undo on the clone, such
// as UF_IMMUTABLE, which keeps a file from being removed, and check the rest on
// the clone before it relies on it.
func CloneDir(srcParent, dstParent *os.File, name string) error {
	err := checkName(name)
	if err != nil {
		return err
	}

	err = withFDs(srcParent, dstParent, func(srcFD, dstFD int) error {
		return unix.Clonefileat(srcFD, name, dstFD, name, cloneFlags)
	})
	if err != nil {
		return fmt.Errorf("reflink: clonefileat %q: %w", name, err)
	}

	return nil
}

// CloneTree clones the entry srcParent/srcName, a file, a directory tree or a
// symlink, to dstParent/dstName with clonefileat(2). It fails with EEXIST when
// the destination exists. Symlinks inside a tree are cloned as symlinks, and
// so are the other special files that the tree holds, so nothing is skipped.
//
// The clone copies mode, xattrs, BSD flags and timestamps of every entry.
func CloneTree(srcParent, dstParent *os.File, srcName, dstName string) (Report, error) {
	err := checkName(srcName)
	if err != nil {
		return emptyReport(), err
	}

	err = checkName(dstName)
	if err != nil {
		return emptyReport(), err
	}

	err = withFDs(srcParent, dstParent, func(srcFD, dstFD int) error {
		return unix.Clonefileat(srcFD, srcName, dstFD, dstName, cloneFlags)
	})
	if err != nil {
		return emptyReport(), fmt.Errorf("reflink: clonefileat %q: %w", srcName, err)
	}

	return emptyReport(), nil
}

// renameExcl is a renameFunc that uses renameatx_np(2) with RENAME_EXCL.
func renameExcl(dirFD int, oldName, newName string) error {
	err := unix.RenameatxNp(dirFD, oldName, dirFD, newName, unix.RENAME_EXCL)
	if err != nil {
		return fmt.Errorf("renameatx_np: %w", err)
	}

	return nil
}

// isUnsupportedErrno matches what clonefile(2) returns on a volume without
// clone support (ENOTSUP), across volumes (EXDEV), and for a source that
// can't be cloned (EINVAL).
func isUnsupportedErrno(err error) bool {
	return errors.Is(err, unix.ENOTSUP) ||
		errors.Is(err, unix.EXDEV) ||
		errors.Is(err, unix.EINVAL)
}
