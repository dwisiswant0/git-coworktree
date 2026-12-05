package reflink_test

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"go.dw1.io/git-coworktree/internal/reflink" //nolint:depguard // the package under test
	"golang.org/x/sys/windows"                  //nolint:depguard // allocation-size probe
)

// The filesystem tests need a real ReFS or Dev Drive volume for clones, and a
// volume without block cloning (typically NTFS) for the unsupported path.
// Each variable lists directories separated like PATH; the tests that need
// them skip when it is unset. docs/CONTRIBUTING.md has the setup.
const (
	reflinkDirsEnv   = "COWORKTREE_TEST_REFLINK_DIRS"   // ReFS / Dev Drive
	noReflinkDirsEnv = "COWORKTREE_TEST_NOREFLINK_DIRS" // NTFS and similar
)

func TestSupported(t *testing.T) {
	if !reflink.Supported {
		t.Fatal("Supported = false on Windows build with a primitive")
	}
}

// fsDirs returns a fresh directory under each directory the variable lists,
// and skips the test when it is unset.
func fsDirs(t *testing.T, env string) []string {
	t.Helper()

	list := os.Getenv(env)
	if list == "" {
		t.Skipf("%s is unset", env)
	}

	bases := filepath.SplitList(list)
	dirs := make([]string, 0, len(bases))

	for _, base := range bases {
		if err := os.MkdirAll(base, 0o700); err != nil {
			t.Fatalf("%s: mkdir %s: %v", env, base, err)
		}

		dir, err := os.MkdirTemp(base, "reflink-test-") //nolint:usetesting // must live on the filesystem under test
		if err != nil {
			t.Fatalf("%s: %v", env, err)
		}

		t.Cleanup(func() {
			_ = os.RemoveAll(dir) //nolint:gosec // dir was just made by MkdirTemp
		})

		dirs = append(dirs, dir)
	}

	return dirs
}

func TestCloneFileReFS(t *testing.T) {
	for _, dir := range fsDirs(t, reflinkDirsEnv) {
		t.Run(filepath.Base(dir), func(t *testing.T) {
			srcPath := filepath.Join(dir, "src.bin")
			payload := bytes.Repeat([]byte("abcdefghijklmnopqrstuvwxyz012345"), 4096)
			if err := os.WriteFile(srcPath, payload, 0o600); err != nil {
				t.Fatal(err)
			}

			src := openFile(t, srcPath)
			dstDir := openFile(t, dir)
			if err := reflink.CloneFile(src, dstDir, "dst.bin", 0o644); err != nil {
				t.Fatalf("CloneFile: %v", err)
			}

			dstPath := filepath.Join(dir, "dst.bin")
			got, err := os.ReadFile(dstPath)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, payload) {
				t.Fatalf("content mismatch: got %d bytes", len(got))
			}

			if err := os.WriteFile(srcPath, []byte("MUTATED"), 0o600); err != nil {
				t.Fatal(err)
			}
			got, err = os.ReadFile(dstPath)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, payload) {
				t.Fatal("destination changed after source mutation; not CoW")
			}
		})
	}
}

func TestCloneFileUnalignedTail(t *testing.T) {
	for _, dir := range fsDirs(t, reflinkDirsEnv) {
		t.Run(filepath.Base(dir), func(t *testing.T) {
			srcPath := filepath.Join(dir, "odd.bin")
			payload := bytes.Repeat([]byte("xyz"), 1000)
			if err := os.WriteFile(srcPath, payload, 0o600); err != nil {
				t.Fatal(err)
			}

			src := openFile(t, srcPath)
			dstDir := openFile(t, dir)
			if err := reflink.CloneFile(src, dstDir, "odd-dst.bin", 0o644); err != nil {
				t.Fatalf("CloneFile: %v", err)
			}

			got, err := os.ReadFile(filepath.Join(dir, "odd-dst.bin"))
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, payload) {
				t.Fatalf("unaligned content mismatch: %d vs %d", len(got), len(payload))
			}
		})
	}
}

func TestCloneFileEmpty(t *testing.T) {
	for _, dir := range fsDirs(t, reflinkDirsEnv) {
		t.Run(filepath.Base(dir), func(t *testing.T) {
			srcPath := filepath.Join(dir, "empty")
			if err := os.WriteFile(srcPath, nil, 0o600); err != nil {
				t.Fatal(err)
			}

			src := openFile(t, srcPath)
			dstDir := openFile(t, dir)
			if err := reflink.CloneFile(src, dstDir, "empty-dst", 0o644); err != nil {
				t.Fatalf("CloneFile empty: %v", err)
			}

			info, err := os.Stat(filepath.Join(dir, "empty-dst"))
			if err != nil || info.Size() != 0 {
				t.Fatalf("empty clone: info=%v err=%v", info, err)
			}
		})
	}
}

func TestCloneFileFailureLeavesNoPartial(t *testing.T) {
	for _, dir := range fsDirs(t, reflinkDirsEnv) {
		t.Run(filepath.Base(dir), func(t *testing.T) {
			srcPath := filepath.Join(dir, "src")
			if err := os.WriteFile(srcPath, []byte("data"), 0o600); err != nil {
				t.Fatal(err)
			}
			dstPath := filepath.Join(dir, "exists")
			if err := os.WriteFile(dstPath, []byte("old"), 0o600); err != nil {
				t.Fatal(err)
			}

			src := openFile(t, srcPath)
			dstDir := openFile(t, dir)
			err := reflink.CloneFile(src, dstDir, "exists", 0o644)
			if err == nil {
				t.Fatal("CloneFile over existing succeeded")
			}
			if reflink.IsUnsupported(err) {
				t.Fatalf("EEXIST must not read as unsupported: %v", err)
			}

			got, err := os.ReadFile(dstPath)
			if err != nil || string(got) != "old" {
				t.Fatalf("existing file was disturbed: %q err=%v", got, err)
			}
		})
	}
}

func TestCloneFileNTFSUnsupported(t *testing.T) {
	for _, dir := range fsDirs(t, noReflinkDirsEnv) {
		t.Run(filepath.Base(dir), func(t *testing.T) {
			srcPath := filepath.Join(dir, "src.bin")
			payload := bytes.Repeat([]byte("n"), 64*1024)
			if err := os.WriteFile(srcPath, payload, 0o600); err != nil {
				t.Fatal(err)
			}

			src := openFile(t, srcPath)
			dstDir := openFile(t, dir)
			err := reflink.CloneFile(src, dstDir, "dst.bin", 0o644)
			if err == nil {
				t.Fatal("CloneFile on a non-cloning volume unexpectedly succeeded")
			}
			if !reflink.IsUnsupported(err) {
				t.Fatalf("CloneFile = %v, want unsupported", err)
			}
			if _, err := os.Stat(filepath.Join(dir, "dst.bin")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("partial file left after unsupported clone: %v", err)
			}
		})
	}
}

func TestRenameNoReplace(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "from"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "taken"), []byte("y"), 0o600); err != nil {
		t.Fatal(err)
	}

	d := openFile(t, dir)
	if err := reflink.RenameNoReplace(d, "from", "to"); err != nil {
		t.Fatalf("RenameNoReplace free name: %v", err)
	}
	if err := reflink.RenameNoReplace(d, "to", "taken"); err == nil {
		t.Fatal("RenameNoReplace over existing succeeded")
	}
}

func TestCloneTreeAndCopyTree(t *testing.T) {
	for _, dir := range fsDirs(t, reflinkDirsEnv) {
		t.Run(filepath.Base(dir), func(t *testing.T) {
			srcRoot := filepath.Join(dir, "src")
			if err := os.MkdirAll(filepath.Join(srcRoot, "sub"), 0o700); err != nil {
				t.Fatal(err)
			}
			payload := []byte("tree-payload\n")
			if err := os.WriteFile(filepath.Join(srcRoot, "sub", "f.txt"), payload, 0o600); err != nil {
				t.Fatal(err)
			}

			srcDir := openFile(t, dir)
			dstDir := openFile(t, dir)

			rep, err := reflink.CloneTree(srcDir, dstDir, "src", "cloned")
			if err != nil {
				t.Fatalf("CloneTree: %v", err)
			}
			if rep.Bytes != 0 {
				t.Fatalf("CloneTree Bytes = %d, want 0", rep.Bytes)
			}
			got, err := os.ReadFile(filepath.Join(dir, "cloned", "sub", "f.txt"))
			if err != nil || !bytes.Equal(got, payload) {
				t.Fatalf("CloneTree content: %q err=%v", got, err)
			}

			rep, err = reflink.CopyTree(srcDir, dstDir, "src", "copied")
			if err != nil {
				t.Fatalf("CopyTree: %v", err)
			}
			if rep.Bytes == 0 {
				t.Fatal("CopyTree Bytes = 0")
			}
		})
	}
}

func TestSharesBlocksEvidence(t *testing.T) {
	for _, dir := range fsDirs(t, reflinkDirsEnv) {
		t.Run(filepath.Base(dir), func(t *testing.T) {
			srcPath := filepath.Join(dir, "big.bin")
			payload := make([]byte, 32<<20) // 32 MiB
			for i := range payload {
				payload[i] = byte(i * 3)
			}
			if err := os.WriteFile(srcPath, payload, 0o600); err != nil {
				t.Fatal(err)
			}

			root := volumeRootOf(t, dir)
			freeBefore := freeBytes(t, root)

			src := openFile(t, srcPath)
			dstDir := openFile(t, dir)
			if err := reflink.CloneFile(src, dstDir, "big-dst.bin", 0o644); err != nil {
				t.Fatal(err)
			}

			freeAfter := freeBytes(t, root)
			used := freeBefore - freeAfter
			sum := sha256.Sum256(payload)
			t.Logf("freeBefore=%d freeAfter=%d used=%d size=%d sha=%x", freeBefore, freeAfter, used, len(payload), sum[:8])

			// A private copy would consume ~32MiB. Shared extents should consume far less
			// (metadata only). Allow up to 2MiB of accounting noise.
			if used > 2<<20 {
				t.Fatalf("clone used %d bytes of volume space for a %d byte file; want << size (CoW)", used, len(payload))
			}

			if err := os.WriteFile(srcPath, bytes.Repeat([]byte("X"), 64), 0o600); err != nil {
				t.Fatal(err)
			}
			got, err := os.ReadFile(filepath.Join(dir, "big-dst.bin"))
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, payload) {
				t.Fatal("destination changed after source mutation; not CoW")
			}
		})
	}
}

func volumeRootOf(t *testing.T, dir string) string {
	t.Helper()
	vol := filepath.VolumeName(dir)
	if vol == "" {
		t.Fatalf("no volume in %q", dir)
	}
	return vol + `\`
}

func freeBytes(t *testing.T, root string) uint64 {
	t.Helper()
	var freeCaller, total, free uint64
	path, err := windows.UTF16PtrFromString(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := windows.GetDiskFreeSpaceEx(path, &freeCaller, &total, &free); err != nil {
		t.Fatal(err)
	}
	return free
}
