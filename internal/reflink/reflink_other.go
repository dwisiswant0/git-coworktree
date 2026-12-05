//go:build !darwin && !linux && !windows

package reflink

import "os"

// Supported reports whether this build has a clone primitive. When it is
// false, every clone fails with an error that [IsUnsupported] recognizes.
const Supported = false

// CloneFile always fails on this platform.
func CloneFile(_, _ *os.File, name string, _ os.FileMode) error {
	err := checkName(name)
	if err != nil {
		return err
	}

	return errUnsupported
}

// CloneDir always fails on this platform.
func CloneDir(_, _ *os.File, name string) error {
	err := checkName(name)
	if err != nil {
		return err
	}

	return errUnsupported
}

// CloneTree always fails on this platform.
func CloneTree(_, _ *os.File, srcName, dstName string) (Report, error) {
	err := checkName(srcName)
	if err != nil {
		return emptyReport(), err
	}

	err = checkName(dstName)
	if err != nil {
		return emptyReport(), err
	}

	return emptyReport(), errUnsupported
}

// CopyTree always fails on this platform.
func CopyTree(srcParent, dstParent *os.File, srcName, dstName string) (Report, error) {
	return CloneTree(srcParent, dstParent, srcName, dstName)
}

// RenameNoReplace always fails on this platform.
func RenameNoReplace(*os.File, string, string) error {
	return errUnsupported
}

// isUnsupportedErrno is false here: errUnsupported is the only unsupported
// error this build produces.
func isUnsupportedErrno(error) bool {
	return false
}
