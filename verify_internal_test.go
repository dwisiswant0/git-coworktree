//go:build !windows

package main

import (
	"context"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"golang.org/x/sys/unix" //nolint:depguard // x/sys is a declared dependency; the tests create FIFOs and read file metadata.
)

// hello is the content of the files that most verify cases name.
const hello = "hello\n"

// twoLines is a two-line blob, and twoLinesCRLF is its CRLF form.
const (
	twoLines     = "one\ntwo\n"
	twoLinesCRLF = "one\r\ntwo\r\n"
)

// lstatOf returns the stat of path, without following a symlink.
func lstatOf(t *testing.T, path string) unix.Stat_t {
	t.Helper()

	var stat unix.Stat_t

	err := unix.Lstat(path, &stat)
	if err != nil {
		t.Fatal(err)
	}

	return stat
}

// blobOID returns the object ID that repo gives a blob with content, as git
// computes it.
func blobOID(t *testing.T, repo git, content string) []byte {
	t.Helper()

	out, err := repo.queryInput(t.Context(), strings.NewReader(content), "hash-object", "--stdin")
	if err != nil {
		t.Fatal(err)
	}

	oid, err := hex.DecodeString(strings.TrimSpace(string(out)))
	if err != nil {
		t.Fatal(err)
	}

	return oid
}

// fileOIDs returns the object ID of each file below root, one git process for all.
func fileOIDs(t *testing.T, repo git, root string, rels []string) [][]byte {
	t.Helper()

	var paths strings.Builder

	for _, rel := range rels {
		paths.WriteString(filepath.Join(root, rel) + "\n")
	}

	out, err := repo.queryInput(t.Context(), strings.NewReader(paths.String()), "hash-object", "--stdin-paths")
	if err != nil {
		t.Fatal(err)
	}

	var oids [][]byte

	for line := range strings.Lines(string(out)) {
		oid, err := hex.DecodeString(strings.TrimSpace(line))
		if err != nil {
			t.Fatal(err)
		}

		oids = append(oids, oid)
	}

	return oids
}

// putPerm is the mode of the files that putFile writes, which no umask changes,
// and so the mode that their verify targets ask for.
const putPerm os.FileMode = 0o600

// putFile writes content to rel below dir, and the directories above it.
func putFile(t *testing.T, dir, rel, content string) {
	t.Helper()

	path := filepath.Join(dir, rel)

	err := os.MkdirAll(filepath.Dir(path), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	err = os.WriteFile(path, []byte(content), putPerm)
	if err != nil {
		t.Fatal(err)
	}
}

func openRoot(t *testing.T, dir string) dirOpener { //nolint:ireturn // The opener varies.
	t.Helper()

	dirs, err := newOpener(dir)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(dirs.close)

	return dirs
}

// verifyCase is a file of TestVerifyClones. blob is the content that the target's
// object ID stands for, and ok whether the file must verify.
type verifyCase struct {
	name string
	blob string
	ok   bool
}

// verifyFixture builds the files that the cases of TestVerifyClones name, in a
// directory with the symlinks, directories and FIFOs that a clone must not be.
func verifyFixture(t *testing.T) string {
	t.Helper()

	root, outside := t.TempDir(), t.TempDir()

	putFile(t, root, fileOK, hello)
	putFile(t, root, "sub/deep/nested.txt", "nested\n")
	putFile(t, root, fileEmpty, "")
	putFile(t, root, "changed.txt", "HELLO\n")
	putFile(t, root, "shorter.txt", "hello")
	putFile(t, root, "longer.txt", hello+"more\n")
	putFile(t, root, "mode.txt", hello)
	putFile(t, outside, "inside.txt", hello)

	err := os.Chmod(filepath.Join(root, "mode.txt"), 0o400)
	if err != nil {
		t.Fatal(err)
	}

	for name, target := range map[string]string{fileLink: fileOK, "dirlink": outside, "sub/deep/up": "../../ok.txt"} {
		err := os.Symlink(target, filepath.Join(root, name))
		if err != nil {
			t.Fatal(err)
		}
	}

	err = os.Mkdir(filepath.Join(root, "adir"), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	err = unix.Mkfifo(filepath.Join(root, "fifo"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	return root
}

// TestVerifyClones checks each way that a file can fail verification, and that
// the files that pass carry the stat that an lstat shows.
func TestVerifyClones(t *testing.T) {
	t.Parallel()

	repo, _ := testRepo(t)
	root := verifyFixture(t)

	cases := []verifyCase{
		{fileOK, hello, true},
		{"sub/deep/nested.txt", "nested\n", true},
		{fileEmpty, "", true},
		{"changed.txt", hello, false},
		{"shorter.txt", hello, false},
		{"longer.txt", hello, false},
		{"mode.txt", hello, false},
		{fileLink, hello, false},
		{"sub/deep/up", hello, false},
		{"dirlink/inside.txt", hello, false},
		{"adir", hello, false},
		{"fifo", hello, false},
		{"absent", hello, false},
		{"absent/dir/file", hello, false},
	}

	targets := make([]verifyTarget, len(cases))
	for idx, tcase := range cases {
		targets[idx] = verifyTarget{path: tcase.name, oid: blobOID(t, repo, tcase.blob), perm: putPerm}
	}

	got := verifyClones(t.Context(), openRoot(t, root), sha1Format(), targets, 3)

	for idx, tcase := range cases {
		if got[idx].ok != tcase.ok {
			t.Errorf("%s: verified = %v, want %v", tcase.name, got[idx].ok, tcase.ok)

			continue
		}

		if !tcase.ok {
			continue
		}

		stat := lstatOf(t, filepath.Join(root, tcase.name))
		if want := statDataOf(&stat); got[idx].stat != want {
			t.Errorf("%s: stat = %+v, want the file's %+v", tcase.name, got[idx].stat, want)
		}
	}
}

func TestVerifyClonesSHA256(t *testing.T) {
	t.Parallel()

	repo, _ := testRepoWith(t, "--object-format=sha256")
	root := t.TempDir()

	putFile(t, root, fileOK, hello)
	putFile(t, root, "bad.txt", "HELLO\n")

	oid := blobOID(t, repo, hello)
	if len(oid) != sha256Format().hashLen {
		t.Fatalf("git's object ID has %d bytes, the format says %d", len(oid), sha256Format().hashLen)
	}

	got := verifyClones(t.Context(), openRoot(t, root), sha256Format(),
		[]verifyTarget{{path: fileOK, oid: oid, perm: putPerm}, {path: "bad.txt", oid: oid, perm: putPerm}}, 2)

	if !got[0].ok || got[1].ok {
		t.Errorf("verified = %v and %v, want true and false", got[0].ok, got[1].ok)
	}

	// The same file doesn't verify against a SHA-1 ID, whatever its length.
	got = verifyClones(t.Context(), openRoot(t, root), sha1Format(),
		[]verifyTarget{{path: fileOK, oid: oid, perm: putPerm}}, 1)
	if got[0].ok {
		t.Error("a SHA-256 object ID verified with SHA-1")
	}
}

func TestObjectFormatOf(t *testing.T) {
	t.Parallel()

	for _, tcase := range []struct {
		oid     string
		hashLen int
		ok      bool
	}{
		{strings.Repeat("a", 40), sha1Format().hashLen, true},
		{strings.Repeat("a", 64), sha256Format().hashLen, true},
		{strings.Repeat("a", 41), 0, false},
		{"", 0, false},
	} {
		got, ok := objectFormatOf(tcase.oid)
		if ok != tcase.ok || got.hashLen != tcase.hashLen {
			t.Errorf("objectFormatOf(%d characters) = %d bytes, %v; want %d bytes, %v",
				len(tcase.oid), got.hashLen, ok, tcase.hashLen, tcase.ok)
		}
	}
}

// TestVerifyClonesWithManyWorkers runs the pool over more directories and files
// than it has workers, with one directory large enough to be split.
func TestVerifyClonesWithManyWorkers(t *testing.T) {
	t.Parallel()

	repo, _ := testRepo(t)
	root := t.TempDir()

	rels := make([]string, 0, 24*7+3*verifyChunk+5)

	for dir := range 24 {
		for file := range 7 {
			rels = append(rels, fmt.Sprintf("d%02d/f%d", dir, file))
		}
	}

	for file := range 3*verifyChunk + 5 {
		rels = append(rels, fmt.Sprintf("wide/f%04d", file))
	}

	for _, rel := range rels {
		putFile(t, root, rel, rel+"\n")
	}

	targets := make([]verifyTarget, len(rels))
	for idx, oid := range fileOIDs(t, repo, root, rels) {
		targets[idx] = verifyTarget{path: rels[idx], oid: oid, perm: putPerm}
	}

	for _, workers := range []int{1, 8} {
		got := verifyClones(t.Context(), openRoot(t, root), sha1Format(), targets, workers)

		for idx, res := range got {
			if !res.ok {
				t.Fatalf("%d workers: %s didn't verify", workers, targets[idx].path)
			}
		}
	}
}

func TestVerifyClonesCanceled(t *testing.T) {
	t.Parallel()

	repo, _ := testRepo(t)
	root := t.TempDir()

	putFile(t, root, "a", "a\n")

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	got := verifyClones(ctx, openRoot(t, root), sha1Format(),
		[]verifyTarget{{path: "a", oid: blobOID(t, repo, "a\n"), perm: putPerm}}, 2)
	if got[0].ok {
		t.Error("a file verified after the context was canceled")
	}
}

// TestCRLFFormOK checks which files hold the CRLF form of their blob: the blob
// with a CR before each LF, and no byte that checkout would leave as it is.
func TestCRLFFormOK(t *testing.T) {
	t.Parallel()

	repo, _ := testRepo(t)

	for _, tcase := range []struct {
		name string
		file string
		blob string
		want bool
	}{
		{name: "text", file: twoLinesCRLF, blob: twoLines, want: true},
		{name: "one line", file: "x\r\n", blob: "x\n", want: true},
		{name: "tab", file: "a\tb\r\n", blob: "a\tb\n", want: true},
		{name: "bytes over 0x7f", file: "\xc3\xa9\r\n", blob: "\xc3\xa9\n", want: true},
		{name: "LF file", file: twoLines, blob: twoLines, want: false},
		{name: "bare LF", file: "one\r\ntwo\n", blob: twoLines, want: false},
		{name: "lone CR", file: "a\rb\r\n", blob: "a\rb\n", want: false},
		{name: "CR at the end", file: "a\r\n\r", blob: "a\n", want: false},
		{name: "two CRs", file: "a\r\r\n", blob: "a\n", want: false},
		{name: "no line break", file: "abc", blob: "abc", want: false},
		{name: "no bytes", file: "", blob: "", want: false},
		{name: "longer than the blob", file: "one\r\ntwo\r\nthree\r\n", blob: twoLines, want: false},
		{name: "other content", file: "one\r\nTWO\r\n", blob: twoLines, want: false},
		{name: "NUL", file: "a\x00\r\n", blob: "a\x00\n", want: false},
		{name: "DEL", file: "a\x7f\r\n", blob: "a\x7f\n", want: false},
		{name: "control", file: "a\x01\r\n", blob: "a\x01\n", want: false},
		{name: "blob with a CR", file: "a\r\nb\r\n", blob: "a\r\nb\r\n", want: false},
	} {
		t.Run(tcase.name, func(t *testing.T) {
			t.Parallel()

			v := newVerifier(sha1Format())

			got := v.crlfFormOK(strings.NewReader(tcase.file), int64(len(tcase.blob)), blobOID(t, repo, tcase.blob))
			if got != tcase.want {
				t.Errorf("crlfFormOK(%q) of the blob %q = %v, want %v", tcase.file, tcase.blob, got, tcase.want)
			}
		})
	}
}

// crlfFormRoot makes the files that TestVerifyClonesCRLFForm verifies, in a new
// directory, and returns that directory.
func crlfFormRoot(t *testing.T) string {
	t.Helper()

	root := t.TempDir()

	putFile(t, root, "crlf.txt", twoLinesCRLF)
	putFile(t, root, "lf.txt", twoLines)
	putFile(t, root, "other.txt", "one\r\nTWO\r\n")
	putFile(t, root, "plain.txt", twoLinesCRLF)

	err := os.Symlink("crlf.txt", filepath.Join(root, "link.txt"))
	if err != nil {
		t.Fatal(err)
	}

	err = os.Mkdir(filepath.Join(root, "adir"), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	return root
}

// TestVerifyClonesCRLFForm checks the targets that must hold the CRLF form of
// their blob: a file that does verifies and stays, and one that doesn't is removed,
// whether or not it is there. A file that isn't a CRLF-form target is left alone.
func TestVerifyClonesCRLFForm(t *testing.T) {
	t.Parallel()

	repo, _ := testRepo(t)
	root := crlfFormRoot(t)

	oid := blobOID(t, repo, twoLines)
	targets := []verifyTarget{
		{path: "crlf.txt", oid: oid, perm: putPerm, size: 8, crlfForm: true},
		{path: "lf.txt", oid: oid, perm: putPerm, size: 8, crlfForm: true},
		{path: "other.txt", oid: oid, perm: putPerm, size: 8, crlfForm: true},
		{path: "link.txt", oid: oid, perm: putPerm, size: 8, crlfForm: true},
		{path: "absent.txt", oid: oid, perm: putPerm, size: 8, crlfForm: true},
		{path: "nodir/x.txt", oid: oid, perm: putPerm, size: 8, crlfForm: true},
		{path: "adir", oid: oid, perm: putPerm, size: 8, crlfForm: true},
		{path: "plain.txt", oid: oid, perm: putPerm, size: 8, crlfForm: false},
	}

	got := verifyClones(t.Context(), openRoot(t, root), sha1Format(), targets, 2)

	for idx, tcase := range []struct {
		name    string
		ok      bool
		gone    bool
		failed  bool
		remains bool
	}{
		{name: "crlf.txt", ok: true, gone: false, failed: false, remains: true},
		{name: "lf.txt", ok: false, gone: true, failed: false, remains: false},
		{name: "other.txt", ok: false, gone: true, failed: false, remains: false},
		{name: "link.txt", ok: false, gone: true, failed: false, remains: false},
		{name: "absent.txt", ok: false, gone: true, failed: false, remains: false},
		{name: "nodir/x.txt", ok: false, gone: true, failed: false, remains: false},
		{name: "adir", ok: false, gone: false, failed: true, remains: true},
		{name: "plain.txt", ok: false, gone: false, failed: false, remains: true},
	} {
		res := got[idx]

		if res.ok != tcase.ok || res.gone != tcase.gone || (res.err != nil) != tcase.failed {
			t.Errorf("%s: ok, gone, failed = %v, %v, %v; want %v, %v, %v",
				tcase.name, res.ok, res.gone, res.err != nil, tcase.ok, tcase.gone, tcase.failed)
		}

		_, statErr := os.Lstat(filepath.Join(root, tcase.name))
		if remains := statErr == nil; remains != tcase.remains {
			t.Errorf("%s exists = %v after verifyClones, want %v", tcase.name, remains, tcase.remains)
		}
	}

	stat := lstatOf(t, filepath.Join(root, "crlf.txt"))
	if want := statDataOf(&stat); got[0].stat != want {
		t.Errorf("crlf.txt: stat = %+v, want the file's %+v", got[0].stat, want)
	}
}

// TestSameFile pins the fields that must agree between the two stats of a file.
func TestSameFile(t *testing.T) {
	t.Parallel()

	file := filepath.Join(t.TempDir(), "f")

	err := os.WriteFile(file, []byte("x"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	base := lstatOf(t, file)

	for name, change := range map[string]func(st *unix.Stat_t){
		keySize:      func(stat *unix.Stat_t) { stat.Size++ },
		keyMtime:     func(stat *unix.Stat_t) { stat.Mtim.Nsec++ },
		"mtime sec":  func(stat *unix.Stat_t) { stat.Mtim.Sec++ },
		keyCtime:     func(stat *unix.Stat_t) { stat.Ctim.Nsec++ },
		"ctime sec":  func(stat *unix.Stat_t) { stat.Ctim.Sec++ },
		"no change?": func(*unix.Stat_t) {},
	} {
		other := base

		change(&other)

		if want := name == "no change?"; sameFile(&base, &other) != want {
			t.Errorf("sameFile after a change of %s = %v, want %v", name, !want, want)
		}
	}
}

// TestVerifyStreamsFiles hashes a file far larger than any buffer and checks
// that the allocations stay a small fraction of its size: the file must never be
// read into memory whole. It runs on its own, with no parallel test running at
// the same time, because it reads the process's allocation counter.
//
//nolint:paralleltest // It reads the process's allocation counter, so no other test may run beside it.
func TestVerifyStreamsFiles(t *testing.T) {
	const size = 96 << 20

	repo, _ := testRepo(t)
	root := t.TempDir()
	path := filepath.Join(root, "big")

	err := os.WriteFile(path, nil, 0o600)
	if err != nil {
		t.Fatal(err)
	}

	err = os.Truncate(path, size)
	if err != nil {
		t.Fatal(err)
	}

	out, err := repo.query(t.Context(), "hash-object", "--", path)
	if err != nil {
		t.Fatal(err)
	}

	oid, err := hex.DecodeString(strings.TrimSpace(string(out)))
	if err != nil {
		t.Fatal(err)
	}

	dirs := openRoot(t, root)
	targets := []verifyTarget{{path: "big", oid: oid, perm: putPerm}}

	var before, after runtime.MemStats

	runtime.GC()
	runtime.ReadMemStats(&before)

	got := verifyClones(t.Context(), dirs, sha1Format(), targets, 1)

	runtime.ReadMemStats(&after)

	if !got[0].ok {
		t.Fatal("the big file didn't verify")
	}

	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > size/8 {
		t.Errorf("verifying a %d MiB file allocated %d MiB, want a buffer's worth", size>>20, allocated>>20)
	}
}
