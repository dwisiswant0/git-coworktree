package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
)

// Git reads the index that this program wrote and prints what it read, and this
// file compares that with what was meant to be written. Git's parser shares no code
// with parseIndex and setStat, so it catches a mistake that readBack can't: one
// wrong offset in the layout that setStat writes gives a file that holds the bytes
// that were written, which readBack accepts, and that git reads differently. Git
// doesn't verify the trailer when it reads, only in fsck, so readBack stays the one
// check that the bytes that were written carry their trailer.
//
// What the comparison expects comes from the files and from read-tree, and not
// from the patched index in memory: for an entry that the patch doesn't cover, what
// read-tree wrote, kept before the patch. A change to such an entry, from a bug in
// the patch, is then a difference that git's reading shows.

// checkLsFiles names the check that compares git's reading of the index with
// what was meant to be written.
const checkLsFiles = "ls-files"

// The keys of "--debug" output that more than one place names.
const (
	keyCtime = "ctime"
	keyMtime = "mtime"
	keySize  = "size"
)

// entryState is the stat and the flags of an entry, without the name's length.
type entryState struct {
	stat  statData
	flags uint32
}

// patchSet is what the patch meant to record, from the stats of the files and
// from core.ignoreStat, and not from the bytes of the index: for the entry
// entry[i], stat[i], and the assume-valid bit if assumeValid. before is every
// entry as read-tree wrote it, taken before the patch changed the index: what an
// entry that the patch doesn't cover must still hold.
type patchSet struct {
	entry       []int
	stat        []statData
	assumeValid bool
	before      []entryState
}

func (set *patchSet) add(entry int, stat statData) {
	set.entry = append(set.entry, entry)
	set.stat = append(set.stat, stat)
}

// gitEntry is an entry as "git ls-files -s --debug -z" prints it.
type gitEntry struct {
	mode  uint32
	oid   string
	stage int
	path  string
	stat  statData
	flags uint32
}

// debugLines are the keys of the five lines that "--debug" prints after an entry.
// The times print as "seconds:nanoseconds"; the rest are single numbers, two to a
// line and separated by a tab.
func debugLines() [][]string {
	return [][]string{{keyCtime}, {keyMtime}, {"dev", "ino"}, {"uid", "gid"}, {keySize, "flags"}}
}

// parseGitEntries reads the output of "git ls-files -s --debug -z": for each
// entry, "<mode> <object ID> <stage>\t<path>" ended by a NUL, and the five lines
// of debugLines. The format of --debug is documented as unstable, so anything
// that doesn't fit is an error, and the caller must not take the index as good.
func parseGitEntries(out []byte) ([]gitEntry, error) {
	var entries []gitEntry

	for len(out) > 0 {
		header, rest, found := bytes.Cut(out, []byte{0})
		if !found {
			return nil, fmt.Errorf("%w: ls-files entry without a NUL", errMalformed)
		}

		var entry gitEntry

		err := entry.parseHeader(header)
		if err != nil {
			return nil, err
		}

		for _, keys := range debugLines() {
			var line []byte

			line, rest, found = bytes.Cut(rest, []byte{'\n'})
			if !found {
				return nil, fmt.Errorf("%w: ls-files --debug line is cut short", errMalformed)
			}

			err = entry.parseDebugLine(string(line), keys)
			if err != nil {
				return nil, err
			}
		}

		entries = append(entries, entry)
		out = rest
	}

	return entries, nil
}

// parseHeader reads "<mode> <object ID> <stage>\t<path>" into the entry.
func (e *gitEntry) parseHeader(header []byte) error {
	meta, path, found := bytes.Cut(header, []byte{'\t'})
	fields := strings.Fields(string(meta))

	if !found || len(fields) != 3 {
		return fmt.Errorf("%w: ls-files record %q", errMalformed, header)
	}

	mode, modeErr := strconv.ParseUint(fields[0], 8, 32)
	stage, stageErr := strconv.Atoi(fields[2])

	if modeErr != nil || stageErr != nil {
		return fmt.Errorf("%w: ls-files record %q", errMalformed, header)
	}

	e.mode, e.oid, e.stage, e.path = uint32(mode), fields[1], stage, string(path)

	return nil
}

// parseDebugLine reads one line of "--debug" output, "  key: value", with the
// keys tab-separated, into the entry.
func (e *gitEntry) parseDebugLine(line string, keys []string) error {
	body, found := strings.CutPrefix(line, "  ")
	parts := strings.Split(body, "\t")

	if !found || len(parts) != len(keys) {
		return fmt.Errorf("%w: ls-files --debug line %q", errMalformed, line)
	}

	for i, part := range parts {
		key, value, found := strings.Cut(part, ": ")
		if !found || key != keys[i] {
			return fmt.Errorf("%w: ls-files --debug line %q", errMalformed, line)
		}

		err := e.set(key, value)
		if err != nil {
			return fmt.Errorf("%w: ls-files --debug line %q: %w", errMalformed, line, err)
		}
	}

	return nil
}

// set stores the value that --debug printed for key. Times are "seconds:nanoseconds",
// and flags are hexadecimal.
func (e *gitEntry) set(key, value string) error {
	number := func(text string, base int) (uint32, error) {
		parsed, err := strconv.ParseUint(text, base, 32)

		return uint32(parsed), err
	}

	var err error

	switch key {
	case keyCtime, keyMtime:
		seconds, nanoseconds, _ := strings.Cut(value, ":")

		sec, secErr := number(seconds, decimal)
		nsec, nsecErr := number(nanoseconds, decimal)
		err = firstError(secErr, nsecErr)

		if key == keyCtime {
			e.stat.ctimeSec, e.stat.ctimeNsec = sec, nsec
		} else {
			e.stat.mtimeSec, e.stat.mtimeNsec = sec, nsec
		}
	case "flags":
		e.flags, err = number(value, hexadecimal)
	default:
		var field uint32

		field, err = number(value, decimal)
		e.setNumber(key, field)
	}

	return err
}

// setNumber stores the stat field that key names.
func (e *gitEntry) setNumber(key string, value uint32) {
	switch key {
	case "dev":
		e.stat.dev = value
	case "ino":
		e.stat.ino = value
	case "uid":
		e.stat.uid = value
	case "gid":
		e.stat.gid = value
	case keySize:
		e.stat.size = value
	}
}

func firstError(errs ...error) error {
	for _, err := range errs {
		if err != nil {
			return err
		}
	}

	return nil
}

// compareWithGit checks every entry that git read against the index that was
// meant to be written: the path, mode, object ID and stage as parsed, and the stat
// and flags as they were meant to be: set's for the entries it covers, and, for
// the rest, what read-tree wrote (set.before) and not what the patched index holds.
func compareWithGit(entries []gitEntry, written *index, set *patchSet) error {
	if len(entries) != len(written.entries) || len(entries) != len(set.before) {
		return fmt.Errorf("%w: git reads %d entries, want %d", errIndexMalformed, len(entries), len(written.entries))
	}

	next := 0

	for num, have := range entries {
		stat, flags := set.before[num].stat, set.before[num].flags

		if next < len(set.entry) && set.entry[next] == num {
			stat = set.stat[next]
			flags |= set.validFlag()
			next++
		}

		if !have.matches(written.entries[num], stat, flags) {
			return fmt.Errorf("%w: git reads entry %d (%.100q) as %+v, want stat %+v",
				errIndexMalformed, num, have.path, have, stat)
		}
	}

	return nil
}

// validFlag returns the assume-valid bit that the patched entries should have.
func (set *patchSet) validFlag() uint32 {
	if set.assumeValid {
		return flagValid
	}

	return 0
}

// matches reports whether git's reading of an entry is the entry, with the stat and
// the flags that it should have.
func (e *gitEntry) matches(want cacheEntry, stat statData, flags uint32) bool {
	return e.path == string(want.name) && e.mode == want.mode && e.stage == want.stage() &&
		e.oid == hex.EncodeToString(want.oid) && e.flags == flags && e.stat == stat
}

// lsFilesCheck has git read the new worktree's index and compares what it prints
// with written and set. A failure to run git or to parse what it prints is a
// failed check, because the format of --debug is unstable.
func (s *seeder) lsFilesCheck(ctx context.Context, written *index, set *patchSet) error {
	out, err := s.dst.query(ctx, "ls-files", "-s", "--debug", "-z")
	if err != nil {
		return err
	}

	entries, err := parseGitEntries(out)
	if err != nil {
		return err
	}

	return compareWithGit(entries, written, set)
}
