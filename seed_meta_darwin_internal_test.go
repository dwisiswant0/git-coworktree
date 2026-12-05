//go:build darwin

package main

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix" //nolint:depguard // x/sys is a declared dependency; the tests set BSD flags and extended attributes.
)

// metaCase changes a file's metadata, and says whether a clone may carry it.
type metaCase struct {
	name  string
	setup func(t *testing.T, path string)
	ok    bool
	flag  bool
}

func metaCases() []metaCase {
	return []metaCase{
		{name: "no attributes", ok: true, flag: false, setup: func(*testing.T, string) {}},
		{name: "provenance only", ok: true, flag: false, setup: func(t *testing.T, path string) {
			t.Helper()
			setxattr(t, path, provenanceXattr)
		}},
		{name: "another attribute", ok: false, flag: false, setup: func(t *testing.T, path string) {
			t.Helper()
			setxattr(t, path, "com.example.extra")
		}},
		{name: "provenance and another attribute", ok: false, flag: false, setup: func(t *testing.T, path string) {
			t.Helper()
			setxattr(t, path, provenanceXattr)
			setxattr(t, path, "com.example.extra")
		}},
		{name: "a BSD flag", ok: false, flag: true, setup: func(t *testing.T, path string) {
			t.Helper()

			err := unix.Chflags(path, unix.UF_NODUMP)
			if err != nil {
				t.Fatal(err)
			}
		}},
	}
}

func TestCloneSafeMetadata(t *testing.T) {
	t.Parallel()

	want := os.FileMode(0o666) &^ umaskOf(t)

	for _, tcase := range metaCases() {
		t.Run(tcase.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			put(t, dir, "f", "12345", want)
			tcase.setup(t, filepath.Join(dir, "f"))

			parent := openDir(t, dir)

			file := openCheckoutFile(parent, "f", 5, want)
			if file != nil {
				_ = file.Close()
			}

			if (file != nil) != tcase.ok {
				t.Errorf("openCheckoutFile opened = %v, want %v", file != nil, tcase.ok)
			}

			// Only a BSD flag is visible on the clone: keepClone doesn't read
			// extended attributes.
			kept, err := keepClone(parent, "f", 5, want)
			if err != nil {
				t.Fatal(err)
			}

			if kept == tcase.flag {
				t.Errorf("keepClone = %v, want %v", kept, !tcase.flag)
			}
		})
	}
}

// TestCloneChecksSeeMetadata covers the checks on a clone, which the scan of a
// directory leaves extended attributes to: verify must not record a clone that
// carries anything but provenance, and removeMismatchedBatch must remove it
// before git's refresh.
func TestCloneChecksSeeMetadata(t *testing.T) {
	t.Parallel()

	repo, _ := testRepo(t)
	oid := blobOID(t, repo, "12345")
	umask := umaskOf(t)
	want := permFile &^ umask

	for _, tcase := range metaCases() {
		t.Run(tcase.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			put(t, dir, "f", "12345", want)
			tcase.setup(t, filepath.Join(dir, "f"))

			got := verifyClones(t.Context(), openRoot(t, dir), sha1Format(),
				[]verifyTarget{{path: "f", oid: oid, perm: want}}, 1)
			if got[0].ok != tcase.ok {
				t.Errorf("verified = %v, want %v", got[0].ok, tcase.ok)
			}

			clone := []seedFile{{path: "f", size: 5, exec: false}}

			_, err := removeMismatchedBatch(openRoot(t, dir), batch{dir: ".", files: clone}, umask)
			if err != nil {
				t.Fatal(err)
			}

			_, err = os.Lstat(filepath.Join(dir, "f"))
			if exists := err == nil; exists != tcase.ok {
				t.Errorf("the clone exists = %v after removeMismatchedBatch, want %v", exists, tcase.ok)
			}
		})
	}
}

func setxattr(t *testing.T, path, name string) {
	t.Helper()

	err := unix.Setxattr(path, name, []byte("x"), 0)
	if err != nil {
		t.Fatal(err)
	}
}
