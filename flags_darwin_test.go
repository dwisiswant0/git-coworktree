package main_test

import (
	"fmt"
	"os"
	"syscall"
	"testing"

	"golang.org/x/sys/unix" //nolint:depguard // x/sys is a declared dependency; the test sets a BSD flag.
)

// testXattr names the extended attribute that setups put on files. macOS
// accepts any name.
const testXattr = "com.example.coworktree"

// bsdFlags returns the BSD file flags (st_flags) of info, such as UF_HIDDEN.
func bsdFlags(info os.FileInfo) string {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return "?"
	}

	return fmt.Sprintf("%#x", stat.Flags)
}

// setNodump sets UF_NODUMP, a BSD flag that a clone would copy.
func setNodump(t *testing.T, path string) {
	t.Helper()

	err := unix.Chflags(path, unix.UF_NODUMP)
	if err != nil {
		t.Fatal(err)
	}
}

// setImmutable sets UF_IMMUTABLE (uchg) on path, a BSD flag that a clone would
// copy and that keeps even the owner from removing the file. The flag comes off
// path and copies, such as the same file in a new worktree, before the test's
// temporary directories are removed.
func setImmutable(t *testing.T, path string, copies ...string) {
	t.Helper()

	err := unix.Chflags(path, unix.UF_IMMUTABLE)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		for _, p := range append([]string{path}, copies...) {
			_ = unix.Chflags(p, 0)
		}
	})
}
