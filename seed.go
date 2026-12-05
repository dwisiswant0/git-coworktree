package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"

	"go.dw1.io/git-coworktree/internal/reflink" //nolint:depguard // the module's own clone primitive; depguard's default list denies every non-stdlib import.
)

// Seeding fills the new worktree with copy-on-write clones of files in the
// source worktree before git's own "reset --hard" runs. It only decides how many
// files share blocks with the source. A file that is missing, differs or fails a
// check gets written by git, so everything here fails closed: any error stops
// seeding, and what is left is git's job.
//
// A clone is kept only if it provably holds the bytes a checkout would write:
// the source file is unmodified, the commit has the same blob at the same path,
// and checkout writes the blob as it is, or its CRLF form for a text file under
// core.autocrlf=true (see withoutConversion). The clone is then hashed against
// those bytes, and the index records it (see record), so that git skips it on
// reset.

// File modes of the entries that seeding clones, as "git ls-files -s" and
// "git ls-tree" print them. Symlinks (120000) and gitlinks (160000) never are.
const (
	modeFile = "100644"
	modeExec = "100755"
)

const (
	// seedWorkers is the number of concurrent clone workers.
	seedWorkers = 4

	// The modes git gives the files (entry.c:86-88) and directories
	// (entry.c:50) it creates, before the umask.
	permFile os.FileMode = 0o666
	permExec os.FileMode = 0o777
	permDir  os.FileMode = 0o777

	// checkAttrFields is the number of records that "git check-attr -z" prints
	// per path and attribute: the path, the attribute and its value.
	checkAttrFields = 3
)

var (
	// errNoClone marks the error that makes seeding stop silently: the file
	// system the first clone tried can't clone.
	errNoClone = errors.New("the file system can't clone files")

	errMalformed = errors.New("unexpected git output")
)

// seedFile is a file that the new commit has with the same mode and blob as the
// source's index, and whose clone seeding may keep.
type seedFile struct {
	path string // slash-separated, relative to the worktree root
	size int64  // size of the blob
	oid  []byte // object ID of the blob
	exec bool
	// crlfForm is set when checkout writes the blob with a CR before each LF. The
	// clone is then larger than the blob, so its size can't be checked; its
	// content is (see crlfFormOK).
	crlfForm bool
}

// checkSize returns the size that a clone must have, or -1 for a file whose
// clone is larger than the blob.
func (f seedFile) checkSize() int64 {
	if f.crlfForm {
		return -1
	}

	return f.size
}

// perm returns the mode that git passes to open(2) when it creates the file; the
// umask applies on top.
func (f seedFile) perm() os.FileMode {
	return checkoutPerm(f.exec)
}

// checkoutPerm returns the mode that git passes to open(2) for a file that is
// executable or not; the umask applies on top.
func checkoutPerm(exec bool) os.FileMode {
	if exec {
		return permExec
	}

	return permFile
}

// cloneFunc clones the open file src into dstDir as name.
type cloneFunc func(src, dstDir *os.File, name string, perm os.FileMode) error

// cloneDirFunc clones the directory name of srcParent to dstParent.
type cloneDirFunc func(srcParent, dstParent *os.File, name string) error

// seeder clones files from a source worktree into a new one.
type seeder struct {
	src source
	// dst targets the new worktree: its dir is the worktree's root.
	dst   git
	umask os.FileMode
	// clone, cloneDir and workers are fields so that tests can replace the
	// primitives and make the order of clones deterministic.
	clone    cloneFunc
	cloneDir cloneDirFunc
	workers  int
	// listing is the source's index listing, if the caller started it while git
	// was still making the worktree. seed starts it itself when it is nil.
	listing *job[[]byte]
	// hashers is the number of workers that verify the clones.
	hashers int
	// inTops is the number of eligible files in the directory clones that the
	// last seed kept. Only tests read it.
	inTops int
	// outcome is what the last seed's patch of the index returned: nil for success,
	// else why it didn't apply or which check failed. Only tests read it.
	outcome error
	// beforeIndexWrite is called with the path of the index before the patch writes
	// it, and afterIndexWrite after, with the index that was written and the stat
	// that it meant to record. Tests use them to cancel seeding, and to corrupt the
	// file.
	beforeIndexWrite func(path string)
	afterIndexWrite  func(path string, written *index, set *patchSet)
}

func newSeeder(src source, dst git, umask os.FileMode, clone cloneFunc) *seeder {
	return &seeder{
		src: src, dst: dst, umask: umask,
		clone: clone, cloneDir: reflink.CloneDir, workers: seedWorkers, listing: nil,
		hashers: verifyWorkers(), inTops: 0, outcome: nil, beforeIndexWrite: nil, afterIndexWrite: nil,
	}
}

// errJobStopped is the cause of the cancellation that stop causes. It is no
// signal, so a git command that it cancels is killed and not asked to exit.
var errJobStopped = errors.New("job stopped")

// job is a query that runs in a goroutine of its own, with a result to wait for.
// Whoever starts a job must end it with stop or wait before it goes on to
// something that the job's git command could disturb, such as removing a
// directory.
type job[T any] struct {
	done   chan struct{}
	cancel context.CancelCauseFunc
	val    T
	err    error
}

// start runs run in a goroutine, under a context that is canceled when ctx is, or
// when the job is stopped.
func start[T any](ctx context.Context, run func(context.Context) (T, error)) *job[T] {
	ctx, cancel := context.WithCancelCause(ctx)
	pending := new(job[T])
	pending.done = make(chan struct{})
	pending.cancel = cancel

	go func() {
		defer close(pending.done)
		defer cancel(nil)

		pending.val, pending.err = run(ctx)
	}()

	return pending
}

// wait returns the result of the job once it has finished.
//
//nolint:ireturn // T is a type parameter standing for a concrete result, not an interface.
func (j *job[T]) wait() (T, error) {
	<-j.done

	return j.val, j.err
}

// stop cancels the job and returns after it has finished. It does nothing for a
// nil job and for one that has finished, so it may follow wait.
func (j *job[T]) stop() {
	if j == nil {
		return
	}

	j.cancel(errJobStopped)
	<-j.done
}

// bestEffort seeds the worktree at commit oid. Seeding never fails the add: it
// prints one warning if it had to stop, and git writes whatever is left. A
// canceled ctx stops it without a warning, because the caller is about to
// remove the worktree.
func (s *seeder) bestEffort(ctx context.Context, oid string) {
	_, err := s.seed(ctx, oid)
	if err != nil && ctx.Err() == nil {
		fmt.Fprintln(os.Stderr, seedWarning(err))
	}
}

// seedWarning returns the one line that reports the error that stopped seeding.
// Git's messages can span lines.
func seedWarning(err error) string {
	return "warning: copy-on-write seeding stopped; git writes the remaining files: " +
		strings.Join(strings.Fields(err.Error()), " ")
}

// seed clones the files of the new worktree's commit oid that qualify, and
// records them in the new worktree's index. It returns, sorted, the paths that
// the per-file pass cloned and kept, and every eligible file of the directory
// clones it kept, even one that the source lost before the clone. Any of them
// can still fail the checks when it is recorded and be left to git. An empty
// result with no error doesn't mean something went wrong: seeding also ends
// silently where it can't apply.
//
// The queries that don't depend on each other run at once: the listing of the
// source's index, the listing of the commit's tree, and the configuration, which
// the index of the new worktree follows. Only "read-tree" writes, and nothing
// stops it but a signal.
//
// Canceling ctx stops seeding: git commands are signaled, and the workers take
// no new file. seed returns only after the last query and the last worker have
// exited, with the cause of the cancellation as its error.
func (s *seeder) seed(ctx context.Context, oid string) ([]string, error) {
	listing := s.listing
	if listing == nil {
		listing = listIndex(ctx, s.src)
	}

	defer listing.stop()

	tree := start(ctx, func(ctx context.Context) ([]byte, error) {
		return s.dst.query(ctx, "ls-tree", "-r", "-l", "-z", oid)
	})

	defer tree.stop()

	prepared := start(ctx, func(ctx context.Context) (seedConfig, error) { return s.prepare(ctx, oid) })

	defer prepared.stop()

	// The config is the first to wait for, because "read-tree" must not be killed
	// halfway: a failure of another query only stops those that only read.
	cfg, err := prepared.wait()
	if err != nil || !cfg.seeds() {
		return nil, err
	}

	indexList, err := listing.wait()
	if err != nil {
		return nil, err
	}

	treeList, err := tree.wait()
	if err != nil {
		return nil, err
	}

	files, err := selectFiles(indexList, treeList, cfg.ignoreCase)
	if err != nil || len(files) == 0 {
		return nil, err
	}

	files, err = s.withoutConversion(ctx, cfg, files)
	if err != nil {
		return nil, err
	}

	return s.cloneAndRecord(ctx, oid, cfg, files)
}

// prepare reads the configuration of the new worktree and, if seeding applies,
// reads the commit oid into its index. The index gives check-attr the commit's
// .gitattributes, and gives record entries to hold the clones' stat data. Without
// an index, reset would rewrite every file.
func (s *seeder) prepare(ctx context.Context, oid string) (seedConfig, error) {
	cfg, err := readSeedConfig(ctx, s.dst)
	if err != nil || !cfg.seeds() {
		return cfg, err
	}

	if cfg.patchIndex {
		cfg.index = patchTarget(ctx, s.dst)
	}

	_, err = s.dst.query(ctx, "read-tree", oid)

	return cfg, err
}

// listIndex starts "git ls-files" in the source. It reads the source only, so it
// needs neither the new worktree nor its commit.
func listIndex(ctx context.Context, src source) *job[[]byte] {
	return start(ctx, func(ctx context.Context) ([]byte, error) {
		return src.git.query(ctx, "ls-files", "-z", "-v", "-s", "-m")
	})
}

// listSourceEarly starts listIndex before the new worktree exists, if the source
// is known by then: when the command runs inside a worktree, that worktree is the
// source, as selectSource says, whatever the new one is. Outside one, the source
// comes from the list of worktrees that "git worktree add" changes, and seed lists
// it later.
func listSourceEarly(ctx context.Context, runner git, toplevel string) *job[[]byte] {
	if toplevel == "" {
		return nil
	}

	var none worktree

	src, _ := selectSource(runner, toplevel, nil, none)

	return listIndex(ctx, src)
}

// abandon stops the listing that the caller started, for a caller that ends
// without calling seed. A nil seeder has none.
func (s *seeder) abandon() {
	if s != nil {
		s.listing.stop()
	}
}

// cloneAndRecord clones files, whole directories first where it can, and
// records the clones in the new worktree's index. The index in cfg, if it is not
// empty, is the one to patch; see record.
func (s *seeder) cloneAndRecord(ctx context.Context, oid string, cfg seedConfig, files []seedFile) ([]string, error) {
	// The first clone that succeeds, whichever pass makes it, ends the probe.
	var probed atomic.Bool

	cloned, rest, err := s.cloneTops(ctx, files, &probed)
	s.inTops = len(cloned)

	if err == nil {
		var more []string

		more, err = s.cloneFiles(ctx, rest, &probed)
		cloned = append(cloned, more...)

		slices.Sort(cloned)
	}

	if errors.Is(err, errNoClone) {
		err = nil
	}

	if ctx.Err() != nil {
		return cloned, fmt.Errorf("seeding canceled: %w", context.Cause(ctx))
	}

	if len(cloned) > 0 {
		gone, recordErr := s.record(ctx, oid, cfg, files, filesAt(files, cloned))
		cloned = withoutPaths(cloned, gone)
		err = errors.Join(err, recordErr)
	}

	return cloned, err
}

// filesAt returns the files whose paths are in paths, in the order of paths.
func filesAt(files []seedFile, paths []string) []seedFile {
	byPath := make(map[string]seedFile, len(files))
	for _, file := range files {
		byPath[file.path] = file
	}

	found := make([]seedFile, 0, len(paths))

	for _, rel := range paths {
		if file, ok := byPath[rel]; ok {
			found = append(found, file)
		}
	}

	return found
}

// withoutPaths returns paths without the entries of gone, keeping their order.
func withoutPaths(paths, gone []string) []string {
	if len(gone) == 0 {
		return paths
	}

	absent := make(map[string]bool, len(gone))
	for _, rel := range gone {
		absent[rel] = true
	}

	return slices.DeleteFunc(paths, func(rel string) bool { return absent[rel] })
}

// anyCRLFForm reports whether one of files is a CRLF-form file.
func anyCRLFForm(files []seedFile) bool {
	return slices.ContainsFunc(files, func(file seedFile) bool { return file.crlfForm })
}

// seedConfig holds the configuration that decides whether seeding applies.
type seedConfig struct {
	sparse     bool
	ignoreCase bool
	autocrlf   bool
	eol        string
	// patchIndex is false if coworktree.patchIndex turns off the patch of the
	// index.
	patchIndex bool
	// index is the file of the new worktree's index that record patches; empty
	// where git's refresh must record the clones.
	index string
	// ignoreStat is core.ignoreStat: checkout then marks every entry that it writes
	// assume-valid, and so must the patch.
	ignoreStat bool
}

// seeds reports whether seeding applies. A sparse checkout would make "reset
// --hard" delete clones outside the patterns (unpack-trees.c:565-578).
func (c seedConfig) seeds() bool {
	return !c.sparse
}

// textCRLF reports whether checkout writes CRLF for a text file: one whose text
// attribute is set or auto, and whose eol attribute is unspecified. That is so
// under core.autocrlf=true and under core.eol=crlf, and with neither, the native
// line ending applies, which is CRLF on Windows. Git compares core.eol without
// regard to case, and reads an unknown value as native.
func (c seedConfig) textCRLF() bool {
	switch {
	case c.autocrlf, strings.EqualFold(c.eol, valueCRLF):
		return true
	case strings.EqualFold(c.eol, valueLF):
		return false
	default:
		return runtime.GOOS == "windows"
	}
}

// readSeedConfig reads the configuration of the new worktree, which includes the
// config.worktree that "git worktree add" copied.
func readSeedConfig(ctx context.Context, dst git) (seedConfig, error) {
	var cfg seedConfig

	var err error

	cfg.sparse, err = configBool(ctx, dst, "core.sparseCheckout", false)
	if err != nil {
		return cfg, err
	}

	cfg.ignoreCase, err = configBool(ctx, dst, "core.ignoreCase", false)
	if err != nil {
		return cfg, err
	}

	cfg.patchIndex, err = configBool(ctx, dst, patchConfigKey, true)
	if err != nil {
		return cfg, err
	}

	cfg.ignoreStat, err = configBool(ctx, dst, "core.ignoreStat", false)
	if err != nil {
		return cfg, err
	}

	cfg.autocrlf, err = autocrlfIsTrue(ctx, dst)
	if err != nil {
		return cfg, err
	}

	cfg.eol, err = configValue(ctx, dst, "core.eol")

	return cfg, err
}

// configBool returns the boolean value of key as git reads it, and fallback if
// it's unset.
func configBool(ctx context.Context, dst git, key string, fallback bool) (bool, error) {
	out, err := dst.query(ctx, "config", "--type=bool", "--default", strconv.FormatBool(fallback), "--get", key)
	if err != nil {
		return false, err
	}

	return strings.TrimSpace(string(out)) == "true", nil
}

// configValue returns the last value of key, or "" if it's unset.
func configValue(ctx context.Context, dst git, key string) (string, error) {
	out, err := dst.query(ctx, "config", "--default", "", "--get", key)

	return strings.TrimSuffix(string(out), "\n"), err
}

// autocrlfIsTrue reports whether core.autocrlf is true. Its third value, "input",
// isn't a boolean to git's config parser, so it can't go through configBool.
func autocrlfIsTrue(ctx context.Context, dst git) (bool, error) {
	raw, err := configValue(ctx, dst, "core.autocrlf")
	if err != nil || strings.EqualFold(raw, "input") {
		return false, err
	}

	return configBool(ctx, dst, "core.autocrlf", false)
}

// indexEntry is a regular file of the source's index.
type indexEntry struct {
	mode string
	oid  string
}

// parseIndexList returns the source files that are safe to clone, from the
// output of "git ls-files -z -v -s -m". Each record is
// "<tag> <mode> <oid> <stage>\t<path>". A path qualifies only if every one of its
// records has tag H (cached, and not assume-unchanged), stage 0 and a regular
// file mode. With -m, git prints a modified entry a second time, tagged C
// (builtin/ls-files.c:433-455), which disqualifies it. Tags h and S mark
// assume-unchanged and skip-worktree entries, whose files may not match the
// index; M marks an unmerged entry.
func parseIndexList(out []byte) (map[string]indexEntry, error) {
	entries := map[string]indexEntry{}
	excluded := map[string]bool{}

	for rec := range splitNUL(out) {
		meta, path, ok := bytes.Cut(rec, []byte{'\t'})

		fields := strings.Fields(string(meta))
		if !ok || len(fields) != 4 {
			return nil, fmt.Errorf("%w: ls-files record %q", errMalformed, rec)
		}

		tag, mode, oid, stage := fields[0], fields[1], fields[2], fields[3]
		name := string(path)

		if tag != "H" || stage != "0" || mode != modeFile && mode != modeExec {
			excluded[name] = true

			continue
		}

		entries[name] = indexEntry{mode: mode, oid: oid}
	}

	for name := range excluded {
		delete(entries, name)
	}

	return entries, nil
}

// treeEntry is an entry of a commit's tree.
type treeEntry struct {
	mode string
	oid  string
	size int64 // -1 for anything but a blob
}

// parseTree returns the entries of "git ls-tree -r -l -z". Each record is
// "<mode> <type> <oid> <size>\t<path>", with "-" as the size of a gitlink.
func parseTree(out []byte) (map[string]treeEntry, error) {
	entries := map[string]treeEntry{}

	for rec := range splitNUL(out) {
		meta, path, ok := bytes.Cut(rec, []byte{'\t'})

		fields := strings.Fields(string(meta))
		if !ok || len(fields) != 4 {
			return nil, fmt.Errorf("%w: ls-tree record %q", errMalformed, rec)
		}

		size := int64(-1)

		if fields[3] != "-" {
			var err error

			size, err = strconv.ParseInt(fields[3], 10, 64)
			if err != nil {
				return nil, fmt.Errorf("%w: ls-tree record %q: %w", errMalformed, rec, err)
			}
		}

		entries[string(path)] = treeEntry{mode: fields[0], oid: fields[2], size: size}
	}

	return entries, nil
}

// selectFiles returns, sorted by path, the files that are clean in the source's
// listing and that the commit has with the same mode and blob.
//
// With ignoreCase, it drops every file that has a name in common with another
// path of the commit that differs in case only, whether that is the file's own
// name or the name of a directory above it (see caseCollisions). Those paths
// share one file or directory on a case-insensitive file system, and what a
// native checkout leaves there depends on the order it writes in. A clone
// followed by reset can leave something else. Pairs that differ only in Unicode
// normalization aren't caught.
func selectFiles(indexList, treeList []byte, ignoreCase bool) ([]seedFile, error) {
	entries, err := parseIndexList(indexList)
	if err != nil {
		return nil, err
	}

	tree, err := parseTree(treeList)
	if err != nil {
		return nil, err
	}

	var collide map[string]bool

	if ignoreCase {
		collide = caseCollisions(tree)
	}

	files := make([]seedFile, 0, len(entries))

	for name, entry := range entries {
		target, ok := tree[name]
		if !ok || target.mode != entry.mode || target.oid != entry.oid {
			continue
		}

		if ignoreCase && hasCollidingName(collide, name) {
			continue
		}

		oid, decodeErr := hex.DecodeString(target.oid)
		if decodeErr != nil {
			return nil, fmt.Errorf("%w: ls-tree object ID %q", errMalformed, target.oid)
		}

		files = append(files, seedFile{
			path: name, size: target.size, oid: oid, exec: entry.mode == modeExec, crlfForm: false,
		})
	}

	slices.SortFunc(files, func(a, b seedFile) int { return strings.Compare(a.path, b.path) })

	return files, nil
}

// caseCollisions returns the lowercase forms of the names that the paths of tree
// spell in more than one way. A name is a path or a directory above one: "Foo"
// and "foo/bar" collide through the names "Foo" and "foo".
func caseCollisions(tree map[string]treeEntry) map[string]bool {
	spelling := make(map[string]string, len(tree))
	collide := map[string]bool{}

	// note records a spelling of a name, and reports whether it was noted before.
	note := func(name string) bool {
		folded := strings.ToLower(name)

		seen, known := spelling[folded]

		switch {
		case !known:
			spelling[folded] = name
		case seen != name:
			collide[folded] = true
		}

		return known && seen == name
	}

	for name := range tree {
		// The directories above a name that was noted before were noted with it.
		for dir := name; dir != "."; dir = path.Dir(dir) {
			if note(dir) {
				break
			}
		}
	}

	return collide
}

// hasCollidingName reports whether the file name, or a directory above it, is one
// of the names that collide.
func hasCollidingName(collide map[string]bool, name string) bool {
	for dir := name; dir != "."; dir = path.Dir(dir) {
		if collide[strings.ToLower(dir)] {
			return true
		}
	}

	return false
}

// The attributes that seeding reads, and the values that "git check-attr" prints
// for an attribute that no .gitattributes line sets, or that one unsets.
const (
	attrFilter      = "filter"
	attrIdent       = "ident"
	attrEncoding    = "working-tree-encoding"
	attrCRLF        = "crlf"
	attrEOL         = "eol"
	attrText        = "text"
	attrUnspecified = "unspecified"
	attrUnset       = "unset"
	valueLF         = "lf"
	valueCRLF       = "crlf"
)

// conversionAttrs returns the attributes that decide what checkout writes for a
// file: those that can change its bytes, and the line-ending ones.
func conversionAttrs() []string {
	return []string{attrFilter, attrIdent, attrEncoding, attrCRLF, attrEOL, attrText}
}

// checkoutKind is what checkout writes for a file of the commit.
type checkoutKind int

const (
	// kindConverted is the zero value. Checkout may write bytes that seeding
	// doesn't model, so the file is left to git.
	kindConverted checkoutKind = iota
	// kindBlob is for a file that checkout writes as the blob.
	kindBlob
	// kindCRLF is for a text file that checkout writes with a CR before each LF,
	// under core.autocrlf=true.
	kindCRLF
)

// withoutConversion keeps the files that checkout writes as the blob, and the
// text files that it writes as the blob's CRLF form, which is marked on the
// file. The others are left to git. A blob's clone is checked by its size and
// its content, as it always was, and the CRLF form by its content alone (see
// crlfFormOK). Without an index to patch, nothing verifies a CRLF-form clone,
// and git's refresh would keep one that is wrong, so those files are left out.
func (s *seeder) withoutConversion(ctx context.Context, cfg seedConfig, files []seedFile) ([]seedFile, error) {
	var paths bytes.Buffer

	for _, f := range files {
		paths.WriteString(f.path)
		paths.WriteByte(0)
	}

	// Without --cached, check-attr reads the attributes the way checkout does: from
	// --attr-source, GIT_ATTR_SOURCE or attr.tree if one is set, else from the
	// worktree, else from the index (attr.c:847-865, 1182-1223). The new worktree
	// has no files yet, so for the last it falls back to the index that read-tree
	// built. --cached would read the index only (attr.c:847-850).
	args := append([]string{"check-attr", "-z", "--stdin"}, conversionAttrs()...)

	out, err := s.dst.queryInput(ctx, &paths, args...)
	if err != nil {
		return nil, err
	}

	kinds, err := checkoutKinds(out, cfg)
	if err != nil {
		return nil, err
	}

	kept := make([]seedFile, 0, len(files))

	for _, file := range files {
		switch kinds[file.path] {
		case kindBlob:
			kept = append(kept, file)
		case kindCRLF:
			if cfg.index != "" {
				file.crlfForm = true
				kept = append(kept, file)
			}
		case kindConverted:
		}
	}

	return kept, nil
}

// checkoutKinds returns the kind of each path in the output of "git check-attr
// -z". Each record triple is "<path> <attr> <value>", and every path has one
// triple for each of conversionAttrs.
func checkoutKinds(out []byte, cfg seedConfig) (map[string]checkoutKind, error) {
	recs := slices.Collect(splitNUL(out))
	if len(recs)%checkAttrFields != 0 {
		return nil, fmt.Errorf("%w: check-attr printed %d records", errMalformed, len(recs))
	}

	attrsOf := map[string]map[string]string{}

	for triple := range slices.Chunk(recs, checkAttrFields) {
		name := string(triple[0])
		if attrsOf[name] == nil {
			attrsOf[name] = make(map[string]string, len(conversionAttrs()))
		}

		attrsOf[name][string(triple[1])] = string(triple[2])
	}

	kinds := make(map[string]checkoutKind, len(attrsOf))

	for name, attrs := range attrsOf {
		if len(attrs) != len(conversionAttrs()) {
			return nil, fmt.Errorf("%w: check-attr printed %d attributes for %q", errMalformed, len(attrs), name)
		}

		kinds[name] = kindOf(attrs, cfg)
	}

	return kinds, nil
}

// kindOf returns what checkout writes for a file whose attributes have the values
// in attrs, under cfg. A set filter, ident, working-tree-encoding or crlf attribute
// can change the bytes, and so does an eol attribute of crlf; an eol attribute of
// lf writes the blob. Otherwise the text attribute decides, and it takes precedence
// over an unset crlf: git reads an unset crlf as binary only where text says nothing.
func kindOf(attrs map[string]string, cfg seedConfig) checkoutKind {
	if convertsBytes(attrs) {
		return kindConverted
	}

	switch attrs[attrEOL] {
	case valueCRLF:
		return kindConverted
	case valueLF:
		return kindBlob
	}

	return textKind(attrs, cfg)
}

// convertsBytes reports whether an attribute that can change the bytes checkout
// writes is set.
func convertsBytes(attrs map[string]string) bool {
	for _, attr := range []string{attrFilter, attrIdent, attrEncoding, attrCRLF} {
		if isSet(attrs[attr]) {
			return true
		}
	}

	return false
}

// textKind is kindOf for a file whose eol attribute is neither crlf nor lf.
func textKind(attrs map[string]string, cfg seedConfig) checkoutKind {
	switch text := attrs[attrText]; {
	case text == attrUnset, text == attrUnspecified && attrs[attrCRLF] == attrUnset:
		return kindBlob
	case text == attrUnspecified:
		if cfg.autocrlf {
			return kindCRLF
		}

		return kindBlob
	case cfg.textCRLF():
		return kindConverted
	default:
		return kindBlob
	}
}

// isSet reports whether a value that check-attr printed sets its attribute.
func isSet(value string) bool {
	return value != attrUnspecified && value != attrUnset
}
