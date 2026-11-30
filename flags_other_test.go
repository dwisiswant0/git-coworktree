//go:build !darwin && !linux && !windows

package main_test

import (
	"os"
	"testing"
)

// testXattr names the extended attribute that setups put on files. It is the
// Linux name, so that the root package's tests build on other platforms; there
// is no run that checks it.
const testXattr = "user.coworktree"

// bsdFlags returns "-": the tests don't read BSD flags on this platform.
func bsdFlags(_ os.FileInfo) string {
	return "-"
}

// setNodump does nothing here.
func setNodump(*testing.T, string) {}

// setImmutable does nothing here.
func setImmutable(*testing.T, string, ...string) {}
