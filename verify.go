//go:build !windows

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"hash"
	"io"
	"maps"
	"os"
	"path"
	"runtime"
	"slices"
	"strconv"
	"sync"

	"github.com/pjbgf/sha1cd" //nolint:depguard // the module's SHA-1: git's own SHA1DC detects collision attacks, and crypto/sha1 doesn't.
	"golang.org/x/sys/unix"   //nolint:depguard // x/sys is a declared dependency; it opens and reads files relative to a directory.
)

// Verifying hashes each clone as the blob that the new worktree's index says it
// is. git's refresh does the same, but on one core, and from cold files. The
// workers here hash in parallel and stream, and hand back the stat of each file
// that matched, for the index.

const (
	// maxVerifyWorkers caps the hashing workers. Past that, the page cache and the
	// directory opens dominate (measured on APFS and XFS).
	maxVerifyWorkers = 8

	// verifyChunk is the most files that a worker takes from one directory in one
	// turn. It splits a directory with thousands of files across the workers.
	verifyChunk = 128

	// hashBufferSize is the size of each worker's read buffer.
	hashBufferSize = 128 << 10

	// The bases that the code reads numbers in.
	decimal     = 10
	hexadecimal = 16
)

// objectFormat is a repository's hash: the one that names its objects and, in an
// index, the trailer.
type objectFormat struct {
	hashLen int
	newHash func() hash.Hash
}

// sha1Format hashes with sha1cd, which detects the collision attacks that git's
// own SHA-1 does: a file that triggers one doesn't verify.
func sha1Format() objectFormat {
	return objectFormat{hashLen: sha1cd.Size, newHash: sha1cd.New}
}

func sha256Format() objectFormat {
	return objectFormat{hashLen: sha256.Size, newHash: sha256.New}
}

// objectFormatOf returns the format whose object IDs are as long as oid, a
// hexadecimal object ID.
func objectFormatOf(oid string) (objectFormat, bool) {
	format, ok := objectFormatOfLen(len(oid) / 2) //nolint:mnd // Two hexadecimal digits for a byte.
	if !ok || len(oid) != 2*format.hashLen {
		return objectFormat{hashLen: 0, newHash: nil}, false
	}

	return format, true
}

// objectFormatOfLen returns the format whose object IDs have hashLen bytes.
func objectFormatOfLen(hashLen int) (objectFormat, bool) {
	for _, format := range []objectFormat{sha1Format(), sha256Format()} {
		if format.hashLen == hashLen {
			return format, true
		}
	}

	return objectFormat{hashLen: 0, newHash: nil}, false
}

// digest appends the sum of hasher to dst, and reports false if it has seen input that
// is a collision attack. Only SHA-1 can tell.
func digest(hasher hash.Hash, dst []byte) ([]byte, bool) {
	if cd, ok := hasher.(sha1cd.CollisionResistantHash); ok {
		sum, collided := cd.CollisionResistantSum(dst)

		return sum, !collided
	}

	return hasher.Sum(dst), true
}

// verifyTarget is a file to verify, the object ID of the blob that it must be,
// and the permission bits that git's checkout would give it.
type verifyTarget struct {
	path string // slash-separated, below the root that the opener opens
	oid  []byte
	perm os.FileMode
}

// verified is the outcome for one target.
type verified struct {
	// stat is what the file's stat was, and is valid only if ok.
	stat statData
	ok   bool
}

// verifyWorkers returns the number of hashing workers for this machine.
func verifyWorkers() int {
	return min(runtime.NumCPU(), maxVerifyWorkers)
}

// verifyJob is the files of one directory that a worker handles in one turn, as
// indexes into the targets.
type verifyJob struct {
	dir   string
	files []int
}

// verifyClones hashes every target with workers goroutines and returns, for
// each, whether the file is a regular file below the opener's root, with no
// symlink on the way, whose mode, flags and extended attributes are checkout's,
// whose bytes hash to the target's object ID, and whose stat didn't change while
// it was read. The result is parallel to targets. A file that fails any of that
// is not ok, and its stat must not reach the index.
//
// A canceled ctx ends the work: the files that no worker reached, and the one it
// interrupted, are not ok.
func verifyClones(
	ctx context.Context, dirs dirOpener, format objectFormat, targets []verifyTarget, workers int,
) []verified {
	results := make([]verified, len(targets))
	jobs := verifyJobs(targets)
	queue := make(chan verifyJob)

	var pool sync.WaitGroup

	for range min(workers, len(jobs)) {
		pool.Go(func() {
			work := newVerifier(format)

			for job := range queue {
				work.verifyDir(ctx, dirs, job, targets, results)
			}
		})
	}

	for _, job := range jobs {
		if ctx.Err() != nil {
			break
		}

		queue <- job
	}

	close(queue)
	pool.Wait()

	return results
}

// verifyJobs groups the targets by directory, in the order of the directories'
// paths, and splits each group into chunks of verifyChunk files.
func verifyJobs(targets []verifyTarget) []verifyJob {
	byDir := map[string][]int{}

	for i, target := range targets {
		dir := path.Dir(target.path)
		byDir[dir] = append(byDir[dir], i)
	}

	jobs := make([]verifyJob, 0, len(byDir))

	for _, dir := range slices.Sorted(maps.Keys(byDir)) {
		for chunk := range slices.Chunk(byDir[dir], verifyChunk) {
			jobs = append(jobs, verifyJob{dir: dir, files: chunk})
		}
	}

	return jobs
}

// verifier is one worker's state: its hash and buffers, reused for every file.
type verifier struct {
	format objectFormat
	hash   hash.Hash
	buf    []byte
	header []byte
	sum    []byte
}

func newVerifier(format objectFormat) *verifier {
	return &verifier{
		format: format, hash: format.newHash(), buf: make([]byte, hashBufferSize),
		header: make([]byte, 0, len("blob ")+20+1), sum: make([]byte, 0, format.hashLen),
	}
}

// verifyDir verifies the files of one job, with one open directory.
func (v *verifier) verifyDir(
	ctx context.Context, dirs dirOpener, job verifyJob, targets []verifyTarget, results []verified,
) {
	if ctx.Err() != nil {
		return
	}

	dir, err := dirs.openDir(job.dir)
	if err != nil {
		// The directory changed since the clone, or is no directory any more: git
		// writes its files.
		return
	}

	defer func() { _ = dir.Close() }()

	for _, i := range job.files {
		if ctx.Err() != nil {
			return
		}

		results[i].stat, results[i].ok = v.verifyFile(ctx, int(dir.Fd()), targets[i])
	}
}

// verifyFile verifies the file of target in the directory dirFD. It opens the
// file without following a symlink, takes its size from the open file, hashes
// the blob header and exactly that many bytes, and asks for the stat again: the
// file counts only if the hash is the object ID and nothing about the file
// changed meanwhile. The second stat is the one the index gets, so what git
// later compares is what this program last saw.
//
// The file must also have the mode, flags and extended attributes that git's
// checkout gives it. A clone copies them from its source, and neither git's
// refresh nor "reset --hard" looks at more of them than the exec bit. The size
// needs no check: the blob header holds it.
func (v *verifier) verifyFile(ctx context.Context, dirFD int, target verifyTarget) (statData, bool) {
	// O_NONBLOCK keeps open(2) from waiting on a FIFO that replaced the file.
	const flags = unix.O_RDONLY | unix.O_NOFOLLOW | unix.O_CLOEXEC | unix.O_NONBLOCK

	var none statData

	fileFD, err := unix.Openat(dirFD, path.Base(target.path), flags, 0)
	if err != nil {
		return none, false
	}

	defer func() { _ = unix.Close(fileFD) }()

	var first, second unix.Stat_t

	err = unix.Fstat(fileFD, &first)
	if err != nil || !hasCheckoutMode(&first, target.perm) || !xattrsCloneSafe(fileFD) {
		return none, false
	}

	if !v.hashesTo(ctx, fileFD, first.Size, target.oid) {
		return none, false
	}

	err = unix.Fstat(fileFD, &second)
	if err != nil || !sameFile(&first, &second) {
		return none, false
	}

	return statDataOf(&second), true
}

// hashesTo reports whether the next size bytes of fileFD, with the header of a
// blob that long, hash to want. It reads them in buffers, never the file whole,
// and fails if the file has fewer bytes.
func (v *verifier) hashesTo(ctx context.Context, fileFD int, size int64, want []byte) bool {
	v.hash.Reset()

	v.header = append(strconv.AppendInt(append(v.header[:0], "blob "...), size, decimal), 0)
	_, _ = v.hash.Write(v.header)

	copied, err := io.CopyBuffer(v.hash, io.LimitReader(fdReader{ctx: ctx, fd: fileFD}, size), v.buf)
	if err != nil || copied != size {
		return false
	}

	sum, ok := digest(v.hash, v.sum[:0])

	return ok && bytes.Equal(sum, want)
}

// sameFile reports whether two stats of one open file agree on what git's racy
// check depends on. A write or a truncation between them changes at least one.
// The inode and device can't differ: both stats come from one descriptor.
func sameFile(a, b *unix.Stat_t) bool {
	return a.Size == b.Size && a.Mtim == b.Mtim && a.Ctim == b.Ctim
}

// fdReader reads from a file descriptor, and stops with the context's error once
// the context ends, so that a canceled run doesn't hash a big file to the end.
type fdReader struct {
	ctx context.Context //nolint:containedctx // A reader that is used for one call and then dropped.
	fd  int
}

func (r fdReader) Read(buf []byte) (int, error) {
	for {
		err := r.ctx.Err()
		if err != nil {
			return 0, fmt.Errorf("read canceled: %w", err)
		}

		got, err := unix.Read(r.fd, buf)

		switch {
		case errors.Is(err, unix.EINTR):
			continue
		case err != nil:
			return 0, fmt.Errorf("read: %w", err)
		case got == 0 && len(buf) > 0:
			return 0, io.EOF
		}

		return got, nil
	}
}
