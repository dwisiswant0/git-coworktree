package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
)

// Recording the clones: git's "update-index --really-refresh" hashes every clone
// on one core. Instead, verifyClones hashes them in parallel, and this file writes
// the stat of the clones that matched into the index that "read-tree" wrote. Git's
// refresh stays as the fallback for every case that this code doesn't handle.

// checkReadBack names the first of the checks that run on the index after it is
// written, which is readBack; the other is lsFilesCheck.
const (
	checkReadBack = "read-back"
)

// patchConfigKey is the setting that turns the patch off: git's refresh then
// records the clones, as it did before.
const patchConfigKey = "coworktree.patchIndex"

var (
	// errPatchSkipped says that the patch didn't apply and left the index as it was.
	errPatchSkipped = errors.New("index not patched")

	errUnknownFormat = errors.New("unknown object format")
)

// checkError says that the index was written and then failed a check. The index
// can't be trusted, and the caller reads it from the tree again.
type checkError struct {
	check string
	err   error
}

func (e *checkError) Error() string { return e.check + ": " + e.err.Error() }
func (e *checkError) Unwrap() error { return e.err }

// skipped returns the error for a patch that didn't apply, because of cause.
func skipped(cause error) error {
	return fmt.Errorf("%w: %w", errPatchSkipped, cause)
}

// patchTarget returns the index file to patch, or "" where git can't say, and
// git's refresh must record the clones.
func patchTarget(ctx context.Context, dst git) string {
	index, err := dst.query(ctx, "rev-parse", "--path-format=absolute", "--git-path", "index")
	if err != nil {
		return ""
	}

	return strings.TrimSpace(string(index))
}

// record makes the new worktree's index describe the clones, the files of
// clones, so that "reset --hard" leaves them alone. The first choice is to patch
// the index that read-tree wrote (patchIndex). If that doesn't apply, git's
// refresh records them, after removeMismatchedClones has removed what the
// refresh would wrongly take for checkout's: every CRLF-form clone, which the
// refresh takes for the blob if it is an LF file, and every clone whose metadata
// the refresh doesn't look at (clonesCopyMetadata). If the patch wrote the index
// and a check failed, the index is read from the tree first, because the file
// can't be trusted. It returns the paths of the clones that it removed. Neither
// fallback prints anything: the refresh child is what shows it.
func (s *seeder) record(
	ctx context.Context, oid string, cfg seedConfig, files, clones []seedFile,
) ([]string, error) {
	var gone []string

	if cfg.index != "" {
		var err error

		gone, err = s.patchIndex(ctx, oid, cfg, clones)
		s.outcome = err

		if err == nil {
			return gone, nil
		}

		if ctx.Err() != nil {
			return gone, fmt.Errorf("seeding canceled: %w", context.Cause(ctx))
		}

		err = s.resetIndexAfter(ctx, oid, s.outcome)
		if err != nil {
			return gone, err
		}
	}

	if clonesCopyMetadata || anyCRLFForm(files) {
		removed, err := s.removeMismatchedClones(ctx, files)

		gone = append(gone, removed...)
		if err != nil {
			return gone, err
		}
	}

	// With core.ignoreStat, checkout marks every entry it writes
	// assume-unchanged (read-cache.c:194-195 in git 2.50.1), and a plain
	// --refresh takes that mark off an entry that lacks it
	// (read-cache.c:1431-1433). The entries here come from read-tree, so they
	// lack it, and --really-refresh keeps the mark that checkout would have
	// set. Otherwise it differs from --refresh only for entries that already
	// have the mark, and in the bookkeeping for an entry that fails
	// (read-cache.c:1358, 1396-1397, 1485, 1567-1573), none of which changes
	// the index's entries.
	//
	// Flag order matters: --really-refresh applies the flags before it, and
	// "--really-refresh -q" exits 1 for a file that needs an update
	// (update-index.c:741-746, 944-962).
	_, err := s.dst.query(ctx, "update-index", "-q", "--really-refresh")

	return gone, err
}

// resetIndexAfter reads the commit oid into the index again if the patch failed
// a check, because the file that it wrote can't be trusted. A patch that skipped
// left the index as read-tree wrote it.
func (s *seeder) resetIndexAfter(ctx context.Context, oid string, outcome error) error {
	_, failed := errors.AsType[*checkError](outcome)
	if !failed {
		return nil
	}

	_, err := s.dst.query(ctx, "read-tree", oid)

	return err
}

// patchIndex verifies the clones against the index at cfg.index, which read-tree
// wrote for the commit oid, and writes the stat of the verified ones into it, and
// the assume-valid mark if cfg.ignoreStat says that checkout would set it. It
// takes index.lock before it reads the index, as git does, so that nothing else
// can write the index between the read and the rename. It returns the paths of
// the clones that it removed (see removals). The error is nil if the index is
// patched and passed its checks, or if no clone verified and so nothing changed.
// An error that wraps errPatchSkipped says that the index is as read-tree left
// it. A *checkError says that the written index failed a check.
func (s *seeder) patchIndex(ctx context.Context, oid string, cfg seedConfig, clones []seedFile) ([]string, error) {
	target := cfg.index

	format, ok := objectFormatOf(oid)
	if !ok {
		return nil, skipped(fmt.Errorf("%w: object ID of %d characters", errUnknownFormat, len(oid)))
	}

	// A lock that exists is another process's, and is left alone.
	lock, err := lockIndex(target)
	if err != nil {
		return nil, skipped(err)
	}

	defer lock.release()

	data, err := os.ReadFile(target) //nolint:gosec // The index of the worktree that this run made, from git.
	if err != nil {
		return nil, skipped(err)
	}

	parsed, err := parseIndex(data, format.hashLen)
	if err != nil {
		return nil, skipped(err)
	}

	targets, entries := parsed.targets(clones, s.umask)

	dirs, err := newOpener(s.dst.dir)
	if err != nil {
		return nil, skipped(err)
	}

	results := verifyClones(ctx, dirs, format, targets, s.hashers)

	dirs.close()

	gone, checkErr := removals(targets, results)
	set := parsed.patch(entries, results, cfg.ignoreStat)

	if ctx.Err() != nil {
		return gone, fmt.Errorf("seeding canceled: %w", context.Cause(ctx))
	}

	if checkErr != nil {
		return gone, checkErr
	}

	if len(set.entry) == 0 {
		return gone, nil
	}

	parsed.seal()

	return gone, s.writeIndex(ctx, target, lock, parsed, &set)
}

// removals returns the paths of the targets whose CRLF-form file the verification
// removed or found absent, and the errors of the removals that failed. A CRLF-form
// file that stays would be kept by git's refresh, so the error must stop seeding.
func removals(targets []verifyTarget, results []verified) ([]string, error) {
	var (
		gone []string
		errs []error
	)

	for i, res := range results {
		if res.gone {
			gone = append(gone, targets[i].path)
		}

		if res.err != nil {
			errs = append(errs, res.err)
		}
	}

	return gone, errors.Join(errs...)
}

// targets returns a verification target for each of the clones, in their order,
// and for each the number of its index entry, or -1 where the index has no
// entry that is a plain regular file. A clone is verified even without an entry,
// because a CRLF-form clone that fails must still be removed. Each target gets
// the permission bits that checkout creates its file with under umask.
func (ix *index) targets(clones []seedFile, umask os.FileMode) ([]verifyTarget, []int) {
	slotOf := make(map[string]int, len(clones))
	targets := make([]verifyTarget, 0, len(clones))
	entries := make([]int, len(clones))

	for slot, file := range clones {
		slotOf[file.path] = slot
		entries[slot] = -1

		targets = append(targets, verifyTarget{
			path: file.path, oid: file.oid, perm: file.perm() &^ umask, size: file.size, crlfForm: file.crlfForm,
		})
	}

	for i, e := range ix.entries {
		if slot, ok := slotOf[string(e.name)]; ok && e.patchable() {
			entries[slot] = i
		}
	}

	return targets, entries
}

// patch writes the stat of every verified result that has an entry into that
// entry, and the assume-valid bit too if assumeValid, as git's checkout sets it
// under core.ignoreStat. It returns what it meant to write.
func (ix *index) patch(entries []int, results []verified, assumeValid bool) patchSet {
	set := patchSet{entry: nil, stat: nil, assumeValid: assumeValid, before: ix.states()}

	for slot, res := range results {
		if !res.ok || entries[slot] < 0 {
			continue
		}

		ix.setStat(entries[slot], res.stat)

		if assumeValid {
			ix.setAssumeValid(entries[slot])
		}

		set.add(entries[slot], res.stat)
	}

	return set
}

// writeIndex renames the lock, which holds written, over the index at target, and
// runs the checks: readBack, and then git's reading of the file (lsFilesCheck).
// set is what the patch meant to record, and what read-tree wrote.
func (s *seeder) writeIndex(ctx context.Context, target string, lock *indexLock, written *index, set *patchSet) error {
	if s.beforeIndexWrite != nil {
		s.beforeIndexWrite(target)
	}

	if ctx.Err() != nil {
		return fmt.Errorf("seeding canceled: %w", context.Cause(ctx))
	}

	err := lock.commit(written.data)
	if err != nil {
		return skipped(err)
	}

	if s.afterIndexWrite != nil {
		s.afterIndexWrite(target, written, set)
	}

	err = readBack(target, written)
	if err != nil {
		return &checkError{check: checkReadBack, err: err}
	}

	err = s.lsFilesCheck(ctx, written, set)
	if err != nil {
		return &checkError{check: checkLsFiles, err: err}
	}

	return nil
}

// readBack reads the index at path again and checks it against want, the index
// that was written. The file must hold want's bytes, whatever they are: what they
// hold is for the check by git to compare with the files and with read-tree. Those
// bytes must carry their trailer, the checksum of the rest, so that an index that
// changed after seal and was written without a fresh trailer fails here: git
// checks the trailer only in fsck.
func readBack(path string, want *index) error {
	data, err := os.ReadFile(path) //nolint:gosec // The index that this run wrote.
	if err != nil {
		return fmt.Errorf("read the index: %w", err)
	}

	if !bytes.Equal(data, want.data) {
		return fmt.Errorf("%w: the file differs from what was written", errIndexMalformed)
	}

	return want.checkTrailer()
}

// indexLock is index.lock: a file that git's commands create to write the index,
// so that two of them don't write at once.
type indexLock struct {
	index string
	file  *os.File
	// done says that commit has run, and that the lock file is gone.
	done bool
}

// lockIndex creates index.lock next to the index at path. It fails with an error
// that wraps [os.ErrExist] if the lock exists.
func lockIndex(path string) (*indexLock, error) {
	//nolint:gosec // Git creates the index with 0666 less the umask, and so does this.
	file, err := os.OpenFile(path+".lock", os.O_WRONLY|os.O_CREATE|os.O_EXCL, permFile)
	if err != nil {
		return nil, fmt.Errorf("lock the index: %w", err)
	}

	return &indexLock{index: path, file: file, done: false}, nil
}

// commit writes data to the lock and renames it over the index. The lock is gone
// afterwards, whether or not it worked.
func (l *indexLock) commit(data []byte) error {
	defer func() { l.done = true }()

	_, err := l.file.Write(data)
	if err != nil {
		l.remove()

		return fmt.Errorf("write the index: %w", err)
	}

	err = l.file.Close()
	if err != nil {
		_ = os.Remove(l.file.Name())

		return fmt.Errorf("write the index: %w", err)
	}

	err = os.Rename(l.file.Name(), l.index)
	if err != nil {
		_ = os.Remove(l.file.Name())

		return fmt.Errorf("replace the index: %w", err)
	}

	return nil
}

// release removes the lock if commit hasn't run. It is safe to defer.
func (l *indexLock) release() {
	if !l.done {
		l.remove()
	}
}

// remove closes and deletes the lock file.
func (l *indexLock) remove() {
	_ = l.file.Close()
	_ = os.Remove(l.file.Name())
}
