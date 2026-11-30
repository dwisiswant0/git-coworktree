package main_test

import (
	"os"
	"testing"
)

// testXattr names the extended attribute that setups put on files. Linux only
// lets a regular user set names in the "user." namespace.
const testXattr = "user.coworktree"

// bsdFlags returns "-": Linux has no BSD file flags.
func bsdFlags(_ os.FileInfo) string {
	return "-"
}

// setNodump does nothing: Linux has no BSD file flags.
func setNodump(*testing.T, string) {}

// setImmutable does nothing: Linux has no BSD file flags, and a clone there is a
// new file that copies no inode flags.
func setImmutable(*testing.T, string, ...string) {}
