//go:build !windows

package main

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// crlfSetup commits text files that checkout writes with CRLF under
// core.autocrlf=true. The fixture's "git add" stores their blobs with LF, and the
// source keeps the CRLF bytes, as a checkout under that setting leaves them.
func crlfSetup(fix *seedFixture) {
	fix.put(fileOK, "ok\r\n", 0o644)
	fix.put(fileDeep, "ok too\r\nmore\r\n", 0o644)
	fix.put(fileExe, "#!/bin/sh\r\n", 0o755)
	fix.put(fileNone, "", 0o644)
}

// lfWant is what checkout writes under core.autocrlf=true for the files of
// eligibleSetup, which the source holds with LF.
func lfWant() map[string]string {
	return map[string]string{
		fileNone: "",
		fileOK:   "ok\r\n",
		fileExe:  "#!/bin/sh\r\n",
		fileDeep: "ok too\r\n",
	}
}

// allFiles are the files that the crlfSetup and eligibleSetup fixtures commit.
func allFiles() []string {
	return []string{fileNone, fileOK, fileExe, fileDeep}
}

// TestSeedKeepsCRLFFormClones checks that a text file whose source holds the CRLF
// form of its blob is cloned and recorded, so that git writes nothing for it.
func TestSeedKeepsCRLFFormClones(t *testing.T) {
	t.Parallel()

	fix := newSeedFixture(t, crlfSetup, keyAutocrlf, "true")

	cloned, err := fix.seeder().seed(t.Context(), fix.oid)
	if err != nil {
		t.Fatal(err)
	}

	if want := []string{fileOK, fileExe, fileDeep}; !slices.Equal(cloned, want) {
		t.Errorf("cloned = %q, want %q", cloned, want)
	}

	// fileNone has no line break, so it is no larger than its blob and isn't cloned:
	// git writes it.
	if left := fix.uncloned(); !slices.Equal(left, []string{fileNone}) {
		t.Errorf("git still has to write %q, want %q", left, []string{fileNone})
	}

	assertWorktreeIsRight(t, fix, allFiles())
}

// TestSeedSkipsLFFilesUnderAutocrlf checks that an LF file, which checkout writes
// with CRLF under core.autocrlf=true, is never cloned. Its clone would be no larger
// than its blob, so none is made, and git writes the CRLF bytes.
func TestSeedSkipsLFFilesUnderAutocrlf(t *testing.T) {
	t.Parallel()

	fix := newSeedFixture(t, eligibleSetup, keyAutocrlf, "true")
	calls := newCloneCalls(nil, nil)

	cloned, err := fix.serial(calls).seed(t.Context(), fix.oid)
	if err != nil {
		t.Fatal(err)
	}

	if len(cloned) != 0 || calls.calls.Load() != 0 {
		t.Errorf("cloned %q in %d calls, want none in none", cloned, calls.calls.Load())
	}

	inside := fix.runner.inWorktree(fix.wt)

	_, err = inside.query(t.Context(), "reset", "--hard", "--quiet")
	if err != nil {
		t.Fatal(err)
	}

	for rel, want := range lfWant() {
		got, err := os.ReadFile(filepath.Join(fix.wt, rel)) //nolint:gosec // The test's own file.
		if err != nil || string(got) != want {
			t.Errorf("%s = %q (%v), want %q", rel, got, err, want)
		}
	}
}

// TestSeedRemovesCRLFFormClonesThatDiffer checks a CRLF-form clone whose bytes are
// not the CRLF form of its blob. It must not stay, and git writes the file.
func TestSeedRemovesCRLFFormClonesThatDiffer(t *testing.T) {
	t.Parallel()

	fix := newSeedFixture(t, crlfSetup, keyAutocrlf, "true")
	dst := filepath.Join(fix.wt, fileOK)
	calls := newCloneCalls(nil, func(_ int, name string) {
		if name == fileOK {
			writeFile(t, dst, "xx\r\n")
		}
	})

	cloned, err := fix.serial(calls).seed(t.Context(), fix.oid)
	if err != nil {
		t.Fatal(err)
	}

	if want := []string{fileExe, fileDeep}; !slices.Equal(cloned, want) {
		t.Errorf("cloned = %q, want %q", cloned, want)
	}

	_, err = os.Lstat(dst)
	if !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the differing clone stays in the new worktree (%v)", err)
	}

	assertWorktreeIsRight(t, fix, allFiles())
}

// TestSeedFallbackRemovesUnverifiedCRLFFormClones checks a patch that stops before
// it verifies any clone, because the index is locked. The clones of CRLF-form files
// are then unverified, and git's refresh would take an LF clone for its blob and
// keep it, so they are all removed before the refresh runs. The lock is taken off
// before git writes the files.
func TestSeedFallbackRemovesUnverifiedCRLFFormClones(t *testing.T) {
	t.Parallel()

	fix := newSeedFixture(t, crlfSetup, keyAutocrlf, "true")
	lock := fix.indexFile() + ".lock"
	dst := filepath.Join(fix.wt, fileOK)

	calls := newCloneCalls(func(call int, _ string) error {
		if call == 1 {
			writeFile(t, lock, "")
		}

		return nil
	}, func(_ int, name string) {
		if name == fileOK {
			writeFile(t, dst, "ok\n")
		}
	})

	// The refresh may or may not need to write the index, so its error is not
	// checked here: what matters is the removal before it.
	cloned, _ := fix.serial(calls).seed(t.Context(), fix.oid)

	if len(cloned) != 0 {
		t.Errorf("cloned = %q, want none: the fallback removes every CRLF-form clone", cloned)
	}

	for _, rel := range []string{fileOK, fileExe, fileDeep} {
		_, err := os.Lstat(filepath.Join(fix.wt, rel))
		if !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s stays in the new worktree before git writes it (%v)", rel, err)
		}
	}

	err := os.Remove(lock)
	if err != nil {
		t.Fatal(err)
	}

	assertWorktreeIsRight(t, fix, allFiles())
}

// TestSeedWithoutPatchLeavesCRLFFormToGit checks that without the patch of the
// index, nothing verifies a CRLF-form clone, so no text file is cloned and git
// writes them all.
func TestSeedWithoutPatchLeavesCRLFFormToGit(t *testing.T) {
	t.Parallel()

	fix := newSeedFixture(t, crlfSetup, keyAutocrlf, "true", patchConfigKey, "false")
	calls := newCloneCalls(nil, nil)

	cloned, err := fix.serial(calls).seed(t.Context(), fix.oid)
	if err != nil {
		t.Fatal(err)
	}

	if len(cloned) != 0 || calls.calls.Load() != 0 {
		t.Errorf("cloned %q in %d calls, want none in none", cloned, calls.calls.Load())
	}

	assertWorktreeIsRight(t, fix, allFiles())
}
