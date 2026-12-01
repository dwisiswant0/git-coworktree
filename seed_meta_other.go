//go:build !darwin && !windows

package main

import (
	"golang.org/x/sys/unix" //nolint:depguard // x/sys is a declared dependency; the signature names its Stat_t.
)

// hasBSDFlags is false: FICLONE copies data only, into a file this program
// creates, so source flags never reach the clone.
func hasBSDFlags(*unix.Stat_t) bool {
	return false
}

// xattrsCloneSafe is true for the same reason.
func xattrsCloneSafe(int) bool {
	return true
}

// clonesCopyMetadata is false: FICLONE copies data only, into a file that this
// program creates with checkout's mode, and there are no directory clones. A
// clone can't carry anything that git's refresh would miss, and keepClone has
// checked its size and mode.
const clonesCopyMetadata = false
