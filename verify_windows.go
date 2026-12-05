package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strconv"
)

func (v *verifier) verifyFile(ctx context.Context, dir *os.File, target verifyTarget) (statData, bool) {
	var none statData

	p := filepath.Join(dir.Name(), path.Base(target.path))
	file, err := os.Open(p) //nolint:gosec // under caller's directory
	if err != nil {
		return none, false
	}
	defer file.Close()

	first, err := file.Stat()
	if err != nil || !first.Mode().IsRegular() {
		return none, false
	}

	if target.crlfForm {
		if !v.crlfFormOK(&ctxReader{ctx: ctx, r: file}, target.size, target.oid) {
			return none, false
		}
	} else if !v.hashesToFile(ctx, file, first.Size(), target.oid) {
		return none, false
	}

	second, err := file.Stat()
	if err != nil || first.Size() != second.Size() || !first.ModTime().Equal(second.ModTime()) {
		return none, false
	}

	st, err := statDataOfHandle(file)
	if err != nil {
		return none, false
	}
	return st, true
}

// removeEntry removes the file name of dir, a CRLF-form clone that failed. A file
// that is absent is removed already.
func removeEntry(dir *os.File, name string) error {
	err := os.Remove(filepath.Join(dir.Name(), name))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove %s: %w", name, err)
	}

	return nil
}

func (v *verifier) hashesToFile(ctx context.Context, file *os.File, size int64, want []byte) bool {
	v.hash.Reset()

	v.header = append(strconv.AppendInt(append(v.header[:0], "blob "...), size, decimal), 0)
	_, _ = v.hash.Write(v.header)

	copied, err := io.CopyBuffer(v.hash, io.LimitReader(&ctxReader{ctx: ctx, r: file}, size), v.buf)
	if err != nil || copied != size {
		return false
	}

	sum, ok := digest(v.hash, v.sum[:0])

	return ok && bytes.Equal(sum, want)
}

type ctxReader struct {
	ctx context.Context //nolint:containedctx // short-lived
	r   io.Reader
}

func (c *ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, fmt.Errorf("read canceled: %w", err)
	}

	return c.r.Read(p) //nolint:wrapcheck // passthrough
}
