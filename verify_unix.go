//go:build darwin || linux

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strconv"

	"golang.org/x/sys/unix" //nolint:depguard // opens and reads files relative to a directory
)

func (v *verifier) verifyFile(ctx context.Context, dir *os.File, target verifyTarget) (statData, bool) {
	dirFD := int(dir.Fd())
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

	if target.crlfForm {
		if !v.crlfFormOK(fdReader{ctx: ctx, fd: fileFD}, target.size, target.oid) {
			return none, false
		}
	} else if !v.hashesTo(ctx, fileFD, first.Size, target.oid) {
		return none, false
	}

	err = unix.Fstat(fileFD, &second)
	if err != nil || !sameFile(&first, &second) {
		return none, false
	}

	return statDataOf(&second), true
}

// removeEntry removes the file name of dir, a CRLF-form clone that failed. A file
// that is absent is removed already.
func removeEntry(dir *os.File, name string) error {
	err := unix.Unlinkat(int(dir.Fd()), name, 0)
	if err != nil && !errors.Is(err, unix.ENOENT) {
		return fmt.Errorf("remove %s: %w", name, err)
	}

	return nil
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
