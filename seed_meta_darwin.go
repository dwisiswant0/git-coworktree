package main

import (
	"golang.org/x/sys/unix" //nolint:depguard // x/sys is a declared dependency; it reads BSD flags and extended attributes.
)

// provenanceXattr is the one extended attribute that git's own checkout leaves
// on files too: macOS adds it to every file a process creates.
const provenanceXattr = "com.apple.provenance"

// clonesCopyMetadata is true: clonefile(2) copies a file's mode, BSD flags and
// extended attributes, and a directory clone copies those of every entry.
const clonesCopyMetadata = true

// hasBSDFlags reports whether the file has BSD flags, such as UF_HIDDEN. A clone
// copies them (clonefile(2)); a file that git creates has none.
func hasBSDFlags(stat *unix.Stat_t) bool {
	return stat.Flags != 0
}

// xattrsCloneSafe reports whether the open file carries no extended attribute
// but provenanceXattr. A clone copies them all. A list that doesn't fit the
// buffer holds something else, and so does an error.
func xattrsCloneSafe(fd int) bool {
	var names [2 * len(provenanceXattr)]byte

	n, err := unix.Flistxattr(fd, names[:])

	return err == nil && (n == 0 || string(names[:n]) == provenanceXattr+"\x00")
}
