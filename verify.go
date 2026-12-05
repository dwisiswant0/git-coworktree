package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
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

// verifyTarget is a file to verify: the object ID of the blob that it must be,
// the permission bits that git's checkout would give it, and the blob's size.
type verifyTarget struct {
	path string // slash-separated, below the root that the opener opens
	oid  []byte
	perm os.FileMode
	size int64
	// crlfForm is set for a file that must hold the CRLF form of the blob (see
	// crlfFormOK). A file that fails is removed, because git's refresh keeps an LF
	// file that it can't tell from the blob.
	crlfForm bool
}

// verified is the outcome for one target.
type verified struct {
	// stat is what the file's stat was, and is valid only if ok.
	stat statData
	ok   bool
	// gone is set for a CRLF-form file that failed and is no longer there.
	gone bool
	// err is set when a CRLF-form file that failed could not be removed.
	err error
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
	out    []byte
}

func newVerifier(format objectFormat) *verifier {
	return &verifier{
		format: format, hash: format.newHash(), buf: make([]byte, hashBufferSize),
		header: make([]byte, 0, len("blob ")+20+1), sum: make([]byte, 0, format.hashLen),
		out: make([]byte, 0, hashBufferSize),
	}
}

// verifyDir verifies the files of one job, with one open directory. A CRLF-form
// file that fails is removed, and an error where it can't be.
func (v *verifier) verifyDir(
	ctx context.Context, dirs dirOpener, job verifyJob, targets []verifyTarget, results []verified,
) {
	if ctx.Err() != nil {
		return
	}

	dir, err := dirs.openDir(job.dir)
	if err != nil {
		// The directory changed since the clone, or is no directory any more. Git
		// writes the files that aren't there, but a CRLF-form file below it that
		// is still there would have to be removed through it.
		for _, i := range job.files {
			if targets[i].crlfForm {
				results[i] = unsettled(err)
			}
		}

		return
	}

	defer func() { _ = dir.Close() }()

	for _, i := range job.files {
		if ctx.Err() != nil {
			return
		}

		results[i].stat, results[i].ok = v.verifyFile(ctx, dir, targets[i])

		if targets[i].crlfForm && !results[i].ok {
			err := removeEntry(dir, path.Base(targets[i].path))
			results[i].gone = err == nil
			results[i].err = err
		}
	}
}

// unsettled is the outcome of a CRLF-form file whose directory can't be opened.
// A file that is absent is gone, and any other error leaves the file in place.
func unsettled(err error) verified {
	var res verified

	if errors.Is(err, os.ErrNotExist) {
		res.gone = true

		return res
	}

	res.err = err

	return res
}

// errNotCRLFForm stops the hash of a file that isn't the CRLF form of its blob.
var errNotCRLFForm = errors.New("not the CRLF form of the blob")

// crlfFormOK reports whether src holds the CRLF form of the blob of size bytes
// whose object ID is want: the blob with a CR before each LF, as checkout writes
// a text blob under core.autocrlf=true. The CR of each CRLF pair is removed while
// hashing, and what is left must be the blob. A file with no CRLF pair is refused,
// so a clone that is no larger than its blob never passes.
func (v *verifier) crlfFormOK(src io.Reader, size int64, want []byte) bool {
	v.hash.Reset()

	v.header = append(strconv.AppendInt(append(v.header[:0], "blob "...), size, decimal), 0)
	_, _ = v.hash.Write(v.header)

	check := crlfCheck{hash: v.hash, out: v.out[:0], size: size, pending: false, pairs: 0, written: 0}

	_, err := io.CopyBuffer(&check, src, v.buf)
	v.out = check.out[:0]

	if err != nil || check.pending || check.pairs == 0 || check.written != size {
		return false
	}

	sum, ok := digest(v.hash, v.sum[:0])

	return ok && bytes.Equal(sum, want)
}

// crlfCheck is the writer that crlfFormOK copies a file into. It hashes the file
// without the CR of each CRLF pair, and refuses what the CRLF form of a text blob
// can't contain: a CR that isn't followed by an LF, an LF that isn't preceded by a
// CR, a NUL, a DEL, and a control character other than tab. Git counts NUL, DEL
// and most controls as nonprintable, and a blob with enough of them is binary,
// which checkout writes as it is. Refusing them all leaves such files to git. It
// also refuses as soon as the bytes without CRs outgrow the blob, so that a file
// of the wrong size isn't read to its end.
type crlfCheck struct {
	hash    hash.Hash
	out     []byte
	size    int64 // the blob's size, which the bytes without their CRs must total
	pending bool  // the last byte was a CR, whose LF is the next byte
	pairs   int   // the CRLF pairs seen
	written int64 // the bytes hashed
}

func (c *crlfCheck) Write(data []byte) (int, error) {
	out := c.out[:0]

	for _, octet := range data {
		switch {
		case c.pending:
			if octet != '\n' {
				return 0, errNotCRLFForm
			}

			c.pending = false
			c.pairs++
		case octet == '\r':
			c.pending = true

			continue
		case octet == '\n', octet != '\t' && (octet < ' ' || octet == 0x7f):
			return 0, errNotCRLFForm
		}

		out = append(out, octet)
	}

	c.out = out
	c.written += int64(len(out))

	if c.written > c.size {
		return 0, errNotCRLFForm
	}

	_, _ = c.hash.Write(out)

	return len(data), nil
}
