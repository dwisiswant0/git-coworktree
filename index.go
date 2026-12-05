package main

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"slices"
)

// This file reads and patches the index that "git read-tree" writes. It knows
// the layout of versions 2, 3 and 4 (Documentation/gitformat-index.adoc), and
// changes nothing but the stat fields of an entry, its assume-valid bit and the
// trailer. Every other byte, the extensions among them, stays as git wrote it.

var (
	// errIndexMalformed marks bytes that this code can't use as an index: bytes that
	// are no index, and an index with a feature that it leaves to git, such as a
	// version other than 2 to 4 or a required extension (the split and sparse
	// indexes).
	errIndexMalformed = errors.New("malformed index")
)

const (
	indexSignature = "DIRC"
	indexHeaderLen = 12

	// The entry starts with ten 32-bit fields, in this order: ctime and mtime (each
	// seconds, then nanoseconds), dev, ino, mode, uid, gid, size. The mode isn't a
	// stat field that the patch writes: it comes from the tree.
	entryModeOff  = 24
	entryFixedLen = 40

	// statFields is the number of stat fields that git records.
	statFields = 9

	// The 16-bit flags that follow the object ID.
	flagNameLen  = 0x0fff
	flagExtended = 0x4000
	// flagValid is the assume-valid bit, git's CE_VALID.
	flagValid = 0x8000
	flagsLen  = 2

	// extFlagsLen is the size of the second flags field of a version 3 or 4 entry
	// with flagExtended. cacheEntry.flags holds it above the first field's 16 bits.
	extFlagsLen   = 2
	extFlagsShift = 16

	// An extension starts with a four-byte signature and a 32-bit length.
	extHeaderLen = 8

	// A signature that starts with a capital letter is optional: git ignores one it
	// doesn't know. Any other can't be ignored.
	extOptionalMin, extOptionalMax = 'A', 'Z'

	version2, version3, version4 = 2, 3, 4

	// entryAlign is what the padding of a version 2 or 3 entry aligns its size to.
	entryAlign = 8

	// maxVarintLen bounds git's offset encoding of a version 4 name.
	maxVarintLen = 10
)

// statData holds the fields that git's struct stat_data keeps for a file, as the
// index stores them: each the low 32 bits of the system's value.
type statData struct {
	ctimeSec, ctimeNsec uint32
	mtimeSec, mtimeNsec uint32
	dev, ino            uint32
	uid, gid            uint32
	size                uint32
}

// cacheEntry is one entry of the index that parseIndex read, which git calls a
// cache entry.
type cacheEntry struct {
	name []byte // the path, which aliases the index for versions 2 and 3
	oid  []byte // aliases the index
	off  int    // where the entry starts in the index
	mode uint32
	// flags is the 16-bit flags field, and the extended flags above it, if the
	// entry has them.
	flags uint32
}

// stage returns the merge stage of the entry: 0 for a resolved path.
func (e cacheEntry) stage() int {
	return int(e.flags>>12) & 3 //nolint:mnd // The stage is the two bits above the 12 of the name's length.
}

// patchable reports whether the entry is a regular file in the normal state: no
// conflict stage, and neither the assume-valid nor an extended flag, such as
// skip-worktree or intent-to-add, that says the entry doesn't mirror a file.
func (e cacheEntry) patchable() bool {
	const typeMask, regular = 0o170000, 0o100000

	return e.flags&^flagNameLen == 0 && e.mode&typeMask == regular
}

// index is a parsed index file. Its data is the file's bytes, which setStat,
// setAssumeValid and seal change in place.
type index struct {
	data    []byte
	hashLen int
	format  objectFormat
	version uint32
	entries []cacheEntry
	// entriesEnd is where the entries end and the extensions start. Only tests read it.
	entriesEnd int
	// exts holds the signature of each extension, in file order. Only tests read it.
	exts []string
	// zeroSum says that the trailer is all zero, which is what index.skipHash
	// writes: git then doesn't check the trailer, and seal leaves it zero.
	zeroSum bool
}

// parseIndex reads the index in data, whose object IDs and trailer are hashLen
// bytes long. It returns an error that wraps errIndexMalformed for bytes that
// aren't an index, or that are one with a version or a required extension that it
// doesn't handle. It reads nothing past data, and doesn't check the trailer.
func parseIndex(data []byte, hashLen int) (*index, error) {
	format, ok := objectFormatOfLen(hashLen)
	if !ok {
		return nil, fmt.Errorf("%w: object IDs of %d bytes", errIndexMalformed, hashLen)
	}

	if len(data) < indexHeaderLen+hashLen || string(data[:len(indexSignature)]) != indexSignature {
		return nil, fmt.Errorf("%w: no index header", errIndexMalformed)
	}

	version := binary.BigEndian.Uint32(data[4:])
	if version < version2 || version > version4 {
		return nil, fmt.Errorf("%w: version %d", errIndexMalformed, version)
	}

	count := binary.BigEndian.Uint32(data[8:])
	end := len(data) - hashLen

	// A header can claim any count, so the capacity comes from what the file can hold.
	room := (end - indexHeaderLen) / (entryFixedLen + hashLen + flagsLen + 1)
	parsed := &index{
		data: data, hashLen: hashLen, format: format, version: version, entriesEnd: 0, exts: nil,
		entries: make([]cacheEntry, 0, min(room, int(min(count, math.MaxInt32)))),
		zeroSum: !slices.ContainsFunc(data[end:], func(b byte) bool { return b != 0 }),
	}

	pos := indexHeaderLen

	var prev []byte

	for range count {
		entry, next, err := parsed.parseEntry(pos, end, prev)
		if err != nil {
			return nil, err
		}

		parsed.entries = append(parsed.entries, entry)
		pos, prev = next, entry.name
	}

	parsed.entriesEnd = pos

	return parsed, parsed.parseExtensions(pos, end)
}

// parseEntry reads the entry that starts at pos. prev is the name of the entry
// before it, which a version 4 name is relative to. It returns the entry and the
// offset where the next one starts.
func (ix *index) parseEntry(pos, end int, prev []byte) (cacheEntry, int, error) {
	data, hashLen := ix.data[:end], ix.hashLen

	if end-pos < entryFixedLen+hashLen+flagsLen {
		return cacheEntry{}, 0, fmt.Errorf("%w: entry at %d is cut short", errIndexMalformed, pos)
	}

	entry := cacheEntry{
		name: nil, off: pos,
		oid:   data[pos+entryFixedLen : pos+entryFixedLen+hashLen],
		mode:  binary.BigEndian.Uint32(data[pos+entryModeOff:]),
		flags: uint32(binary.BigEndian.Uint16(data[pos+entryFixedLen+hashLen:])),
	}
	nameAt := pos + entryFixedLen + hashLen + flagsLen

	if entry.flags&flagExtended != 0 {
		if ix.version == version2 || end-nameAt < extFlagsLen {
			return cacheEntry{}, 0, fmt.Errorf("%w: extended flags at %d", errIndexMalformed, pos)
		}

		entry.flags |= uint32(binary.BigEndian.Uint16(data[nameAt:])) << extFlagsShift
		nameAt += extFlagsLen
	}

	if ix.version == version4 {
		return parseEntryV4(data, entry, nameAt, prev)
	}

	return parseEntryPadded(data, entry, nameAt)
}

// parseEntryPadded reads the name of a version 2 or 3 entry: the whole path, a
// NUL, and NULs up to a multiple of eight bytes for the entry. The flags hold the
// length of the path, or flagNameLen if it is that long or longer.
func parseEntryPadded(data []byte, entry cacheEntry, nameAt int) (cacheEntry, int, error) {
	length := int(entry.flags & flagNameLen)

	if length == flagNameLen {
		nul := bytes.IndexByte(data[nameAt:], 0)
		if nul < 0 {
			return cacheEntry{}, 0, fmt.Errorf("%w: unterminated name at %d", errIndexMalformed, entry.off)
		}

		length = nul
	}

	next := entry.off + (nameAt-entry.off+length+entryAlign)&^(entryAlign-1)
	if next > len(data) || data[nameAt+length] != 0 {
		return cacheEntry{}, 0, fmt.Errorf("%w: bad name at %d", errIndexMalformed, entry.off)
	}

	entry.name = data[nameAt : nameAt+length]

	return entry, next, nil
}

// parseEntryV4 reads the name of a version 4 entry: a count of bytes to cut from
// the end of the previous entry's name, in git's offset encoding, then the rest
// of the name up to a NUL.
func parseEntryV4(data []byte, entry cacheEntry, nameAt int, prev []byte) (cacheEntry, int, error) {
	strip, used, ok := decodeVarint(data[nameAt:])
	if !ok || strip > uint64(len(prev)) {
		return cacheEntry{}, 0, fmt.Errorf("%w: bad name prefix at %d", errIndexMalformed, entry.off)
	}

	suffixAt := nameAt + used

	nul := bytes.IndexByte(data[suffixAt:], 0)
	if nul < 0 {
		return cacheEntry{}, 0, fmt.Errorf("%w: unterminated name at %d", errIndexMalformed, entry.off)
	}

	keep := len(prev) - int(strip) //nolint:gosec // strip is at most len(prev).
	entry.name = append(append(make([]byte, 0, keep+nul), prev[:keep]...), data[suffixAt:suffixAt+nul]...)

	return entry, suffixAt + nul + 1, nil
}

// decodeVarint reads git's offset encoding (varint.c): seven bits per byte, most
// significant group first, with one added for each continuation. It returns the
// value and the number of bytes used.
func decodeVarint(buf []byte) (uint64, int, bool) {
	const more, low = 0x80, 0x7f

	if len(buf) == 0 {
		return 0, 0, false
	}

	val := uint64(buf[0] & low)
	used := 1

	for buf[used-1]&more != 0 {
		if used >= len(buf) || used >= maxVarintLen {
			return 0, 0, false
		}

		val = (val+1)<<7 | uint64(buf[used]&low) //nolint:mnd // Seven bits per byte.
		used++
	}

	return val, used, true
}

// parseExtensions reads the extensions between pos and end, and refuses an index
// that has one that git can't ignore.
func (ix *index) parseExtensions(pos, end int) error {
	for pos < end {
		if end-pos < extHeaderLen {
			return fmt.Errorf("%w: extension at %d is cut short", errIndexMalformed, pos)
		}

		sig := string(ix.data[pos : pos+len(indexSignature)])
		size := binary.BigEndian.Uint32(ix.data[pos+len(indexSignature):])
		pos += extHeaderLen

		if int64(size) > int64(end-pos) {
			return fmt.Errorf("%w: extension %q is cut short", errIndexMalformed, sig)
		}

		if sig[0] < extOptionalMin || sig[0] > extOptionalMax {
			return fmt.Errorf("%w: required extension %q", errIndexMalformed, sig)
		}

		ix.exts = append(ix.exts, sig)
		pos += int(size)
	}

	return nil
}

// fields returns the fields of stat in the order that an entry stores them.
func (stat *statData) fields() [statFields]*uint32 {
	return [...]*uint32{
		&stat.ctimeSec, &stat.ctimeNsec, &stat.mtimeSec, &stat.mtimeNsec, &stat.dev, &stat.ino,
		&stat.uid, &stat.gid, &stat.size,
	}
}

// statOffsets are the places of the fields of statData.fields in an entry. The mode
// is between the inode and the owner, and isn't one of them.
func statOffsets() [statFields]int {
	return [...]int{0, 4, 8, 12, 16, 20, 28, 32, 36}
}

// setStat overwrites the stat fields of entry i, and nothing else.
func (ix *index) setStat(i int, stat statData) {
	rec := ix.data[ix.entries[i].off:]
	offsets := statOffsets()

	for field, val := range stat.fields() {
		binary.BigEndian.PutUint32(rec[offsets[field]:], *val)
	}
}

// setAssumeValid sets the assume-valid bit of entry i and changes nothing else. Git
// sets it on every entry that checkout writes under core.ignoreStat
// (fill_stat_cache_info in read-cache.c). The bit is in the 16-bit flags that
// every version has, so neither an extended flag nor the v4 name needs a change.
func (ix *index) setAssumeValid(i int) {
	entry := &ix.entries[i]
	at := entry.off + entryFixedLen + ix.hashLen

	binary.BigEndian.PutUint16(ix.data[at:], binary.BigEndian.Uint16(ix.data[at:])|flagValid)

	entry.flags |= flagValid
}

// states returns the stat and the flags of every entry, as the index holds them now.
func (ix *index) states() []entryState {
	states := make([]entryState, len(ix.entries))

	for num, entry := range ix.entries {
		states[num] = entryState{stat: ix.statAt(num), flags: entry.flags &^ flagNameLen}
	}

	return states
}

// statAt returns the stat fields of entry i.
func (ix *index) statAt(i int) statData {
	rec := ix.data[ix.entries[i].off:]
	offsets := statOffsets()

	var stat statData

	for field, val := range stat.fields() {
		*val = binary.BigEndian.Uint32(rec[offsets[field]:])
	}

	return stat
}

// trailerSum computes the checksum of everything before the trailer.
func (ix *index) trailerSum() []byte {
	h := ix.format.newHash()
	_, _ = h.Write(ix.data[:len(ix.data)-ix.hashLen])

	sum, _ := digest(h, nil)

	return sum
}

// seal computes the trailer again after a change, unless the index has the zero
// trailer that index.skipHash writes, which stays zero.
func (ix *index) seal() {
	if ix.zeroSum {
		return
	}

	copy(ix.data[len(ix.data)-ix.hashLen:], ix.trailerSum())
}

// checkTrailer reports whether the trailer is the checksum of the rest. A zero
// trailer passes, as for git, which doesn't check it.
func (ix *index) checkTrailer() error {
	if ix.zeroSum {
		return nil
	}

	if !bytes.Equal(ix.trailerSum(), ix.data[len(ix.data)-ix.hashLen:]) {
		return fmt.Errorf("%w: the trailer is not the checksum of the index", errIndexMalformed)
	}

	return nil
}
