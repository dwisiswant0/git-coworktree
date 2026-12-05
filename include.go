package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"iter"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/spf13/pflag" //nolint:depguard // pflag is a declared dependency; it parses the options of "include".

	"go.dw1.io/git-coworktree/internal/reflink" //nolint:depguard // the module's own clone primitive; depguard's default list denies every non-stdlib import.
)

// A source worktree opts in to copying ignored files by having a .worktreeinclude
// file at its root. The file uses gitignore syntax. An entry is placed in the
// target worktree only if the file lists it and git ignores it, so a tracked file
// is never duplicated. Both "add" and "include" run the steps below.
//
//  1. Git does the matching (selectEntries). The tool has no gitignore logic.
//  2. decide checks the entry against what the target holds, and places nothing
//     over an existing file or in a directory that a commit tracks.
//  3. place clones the entry, or copies it where the file system can't clone,
//     under a temporary name and then renames it into place. A run that dies
//     part-way leaves the temporary entry and never a partial one under the real
//     name. The next run removes it, whether it then places the entry or skips it.

const (
	includeFile = ".worktreeinclude"

	// tempPrefix starts the name of an entry while it is being written. No tool
	// writes such a name, and a later run recognizes what an earlier one left.
	tempPrefix = ".coworktree-"

	// tempHashBytes is how much of the entry name's hash the temporary name keeps.
	tempHashBytes = 8

	skipSpecial = "not a regular file, directory or symlink"

	// ownerRWX lets the owner list, enter and change a directory.
	ownerRWX os.FileMode = 0o700
)

var (
	errIncludeUsage       = errors.New("usage: git coworktree include [-h] <path>")
	errIncludeUnsupported = errors.New("include is not supported on this platform")
	errBareTarget         = errors.New("a bare repository has no files to include into")
	errNoSource           = errors.New("no worktree to include files from")
	errSourceIsTarget     = errors.New("the source worktree is the target; run from another worktree")
)

const includeHelp = `usage: git coworktree include [-h] <path>

Copy the ignored files that the source worktree's .worktreeinclude lists into
the worktree at <path>, without overwriting anything. The source is the worktree
you run this in. Elsewhere it is a linked worktree whose HEAD matches <path>'s,
else the first one listed.
`

// treeFunc writes the entry srcParent/srcName to dstParent/dstName as a clone.
type treeFunc func(srcParent, dstParent *os.File, srcName, dstName string) (reflink.Report, error)

// runInclude runs "git coworktree include". clone is what places an entry
// where the file system can clone.
func runInclude(runner git, args []string, clone treeFunc) error {
	var help toggle

	flagSet := pflag.NewFlagSet(subInclude, pflag.ContinueOnError)
	flagSet.SetOutput(io.Discard)

	flagSet.VarPF(&help, "help", "h", "").NoOptDefVal = flagOn

	err := flagSet.Parse(args)
	if err != nil {
		return fmt.Errorf("%w: %w", err, errIncludeUsage)
	}

	if help.enabled() {
		_, err = io.WriteString(os.Stdout, includeHelp)
		if err != nil {
			return fmt.Errorf("print the usage: %w", err)
		}

		return nil
	}

	if flagSet.NArg() != 1 {
		return errIncludeUsage
	}

	if !reflink.Supported {
		return errIncludeUnsupported
	}

	inc, err := includerFor(runner, flagSet.Arg(0))
	if err != nil {
		return err
	}

	inc.clone = clone

	return inc.apply(context.Background())
}

// includerFor returns what applies the include file to the registered worktree
// at where. The source is chosen as "add" chooses it.
func includerFor(runner git, where string) (*includer, error) {
	_, err := os.Stat(where)
	if err != nil {
		return nil, fmt.Errorf("find the worktree: %w", err)
	}

	list, err := listWorktrees(runner)
	if err != nil {
		return nil, err
	}

	target, err := findCreated(list, where)
	if err != nil {
		return nil, err
	}

	if target.bare {
		return nil, fmt.Errorf("%w: %s", errBareTarget, target.path)
	}

	src, ok := selectSource(runner, topLevel(runner), list, target)
	if !ok {
		return nil, errNoSource
	}

	if sameDir(src.root, target.path) {
		return nil, fmt.Errorf("%w: %s", errSourceIsTarget, target.path)
	}

	return newIncluder(src, runner.inWorktree(target.path), list), nil
}

// includeAfterAdd applies the include file to the worktree that "add" made. A
// failure is a warning: the worktree is complete without the ignored files.
func includeAfterAdd(inc *includer) {
	err := inc.apply(context.Background())
	if err != nil {
		fmt.Fprintln(os.Stderr, "warning: "+includeFile+": "+strings.Join(strings.Fields(err.Error()), " "))
	}
}

// sameDir reports whether left and right are the same directory.
func sameDir(left, right string) bool {
	first, err := os.Stat(left)
	if err != nil {
		return false
	}

	second, err := os.Stat(right)

	return err == nil && os.SameFile(first, second)
}

// includer applies a source worktree's include file to a target worktree.
type includer struct {
	src source
	// dst targets the worktree that gets the files: its dir is the worktree's root.
	dst  git
	list []worktree
	// clone, copyTree and log are fields so that tests can slow the writes down and
	// read the notices.
	clone    treeFunc
	copyTree treeFunc
	log      io.Writer
}

func newIncluder(src source, dst git, list []worktree) *includer {
	return &includer{src: src, dst: dst, list: list, clone: reflink.CloneTree, copyTree: reflink.CopyTree, log: os.Stderr}
}

// roots are the two worktrees, opened for confinement: every read of the source
// goes through its root and every write to the target through its own, so a
// symlink in either tree can't lead out of it.
type roots struct {
	src *os.Root
	dst *os.Root
}

// parents are the directories of both worktrees that hold an entry.
type parents struct {
	src *os.File
	dst *os.File
}

func (p parents) close() {
	_ = p.src.Close()
	_ = p.dst.Close()
}

// open opens dir, "." for the root, in both worktrees. It creates the directory
// in the target first.
func (trees roots) open(dir string) (parents, error) {
	if dir != "." {
		err := trees.dst.MkdirAll(dir, permDir)
		if err != nil {
			return parents{src: nil, dst: nil}, fmt.Errorf("create the parent directory: %w", err)
		}
	}

	src, err := trees.src.Open(dir)
	if err != nil {
		return parents{src: nil, dst: nil}, fmt.Errorf("open the source directory: %w", err)
	}

	dst, err := trees.dst.Open(dir)
	if err != nil {
		_ = src.Close()

		return parents{src: nil, dst: nil}, fmt.Errorf("open the target directory: %w", err)
	}

	return parents{src: src, dst: dst}, nil
}

// copied counts what the fallback copy wrote.
type copied struct {
	entries int
	bytes   int64
}

// apply places what the include file selects. It stops at the first error;
// entries placed before it stay.
func (inc *includer) apply(ctx context.Context) error {
	entries, err := inc.entries(ctx)
	if err != nil || len(entries) == 0 {
		return err
	}

	tracked, err := inc.tracked(ctx)
	if err != nil {
		return err
	}

	src, err := os.OpenRoot(inc.src.root)
	if err != nil {
		return fmt.Errorf("open the source worktree: %w", err)
	}

	defer func() { _ = src.Close() }()

	dst, err := os.OpenRoot(inc.dst.dir)
	if err != nil {
		return fmt.Errorf("open the target worktree: %w", err)
	}

	defer func() { _ = dst.Close() }()

	var total copied

	defer func() { inc.noticeCopies(total) }()

	for _, entry := range entries {
		err = inc.include(roots{src: src, dst: dst}, tracked, entry, &total)
		if err != nil {
			return fmt.Errorf("%s: %w", entry, err)
		}
	}

	return nil
}

// entries returns what the include file selects, or nothing when the source has
// none.
func (inc *includer) entries(ctx context.Context) ([]string, error) {
	_, err := os.Stat(filepath.Join(inc.src.root, includeFile))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}

	if err != nil {
		return nil, fmt.Errorf("read %s: %w", includeFile, err)
	}

	args := []string{"ls-files", "-z", "--others", "--ignored", "--directory"}

	ignored, err := inc.src.git.query(ctx, slices.Concat(args, []string{"--exclude-standard"})...)
	if err != nil {
		return nil, err
	}

	listed, err := inc.src.git.query(ctx, slices.Concat(args, []string{"--exclude-from=" + includeFile})...)
	if err != nil {
		return nil, err
	}

	return outsideWorktrees(selectEntries(ignored, listed), inc.src.root, inc.otherWorktrees())
}

// otherWorktrees returns the paths of the registered worktrees except the
// source.
func (inc *includer) otherWorktrees() []string {
	var others []string

	for _, wt := range inc.list {
		if !sameDir(wt.path, inc.src.root) {
			others = append(others, filepath.Clean(wt.path))
		}
	}

	return others
}

// tracked returns what the indexes of the source and of the target track. A
// worktree's index lists skip-worktree entries too, so a directory that a sparse
// checkout leaves out still counts.
func (inc *includer) tracked(ctx context.Context) (trackedPaths, error) {
	paths := trackedPaths{}

	for _, runner := range []git{inc.src.git, inc.dst} {
		out, err := runner.query(ctx, "ls-files", "-z")
		if err != nil {
			return nil, err
		}

		paths.add(out)
	}

	return paths, nil
}

// include places one entry, or says why it doesn't.
func (inc *includer) include(trees roots, tracked trackedPaths, entry string, total *copied) error {
	// A skipped entry has a leftover too: the run that died may have written it
	// before the destination appeared. It is untracked, so it would block git from
	// removing the worktree.
	err := trees.clearLeftover(entry)
	if err != nil {
		return err
	}

	verdict, err := decide(entry, tracked.has, trees.kindOf)
	if err != nil {
		return err
	}

	if !verdict.place {
		inc.noticef("skipped %s: %s", entry, verdict.reason)

		return nil
	}

	return inc.place(trees, entry, total)
}

// place writes the entry under a temporary name next to its destination, and
// renames it into place without replacing anything.
func (inc *includer) place(trees roots, entry string, total *copied) error {
	dir, name := splitEntry(entry)

	dirs, err := trees.open(dir)
	if err != nil {
		return err
	}

	defer dirs.close()

	temp := tempName(name)
	tempPath := path.Join(dir, temp)

	// After the rename there is nothing to remove. After a failure, or a skip,
	// this clears what the entry left. If it fails, the next run removes it.
	defer func() { _ = removeTree(trees.dst, tempPath) }()

	report, wasCopied, err := inc.write(trees, dirs, tempPath, name, temp)
	if errors.Is(err, reflink.ErrSpecialFile) {
		inc.warnf("skipped %s: %s", entry, skipSpecial)

		return nil
	}

	if err != nil {
		return err
	}

	err = reflink.RenameNoReplace(dirs.dst, temp, name)
	if errors.Is(err, fs.ErrExist) {
		// Something created the destination since decide looked.
		inc.noticef("skipped %s: destination exists", entry)

		return nil
	}

	if err != nil {
		return fmt.Errorf("move the entry into place: %w", err)
	}

	for _, skipped := range report.Skipped {
		inc.warnf("skipped %s: %s", path.Join(dir, skipped), skipSpecial)
	}

	if wasCopied {
		total.entries++
		total.bytes += report.Bytes
	}

	return nil
}

// write clones the entry name to temp, and copies it where the file system
// can't clone. It reports whether it copied. tempPath is temp in the target's
// root.
func (inc *includer) write(trees roots, dirs parents, tempPath, name, temp string) (reflink.Report, bool, error) {
	report, err := inc.clone(dirs.src, dirs.dst, name, temp)
	if !reflink.IsUnsupported(err) {
		return report, false, err
	}

	// The failed clone can have left part of the tree, and a copy needs the name
	// free.
	err = removeTree(trees.dst, tempPath)
	if err != nil {
		return reflink.Report{Bytes: 0, Skipped: nil}, false, fmt.Errorf("remove the partial clone: %w", err)
	}

	report, err = inc.copyTree(dirs.src, dirs.dst, name, temp)
	if err != nil {
		return report, true, fmt.Errorf("copy: %w", err)
	}

	return report, true, nil
}

// noticef prints one line that says what the step skipped or how it copied.
func (inc *includer) noticef(format string, args ...any) {
	_, _ = fmt.Fprintf(inc.log, "notice: "+includeFile+": "+format+"\n", args...)
}

// warnf prints one line about an entry or a part of one that wasn't placed.
func (inc *includer) warnf(format string, args ...any) {
	_, _ = fmt.Fprintf(inc.log, "warning: "+includeFile+": "+format+"\n", args...)
}

// noticeCopies prints the one notice for the whole step when it had to copy.
func (inc *includer) noticeCopies(total copied) {
	if total.entries > 0 {
		inc.noticef("copy-on-write unsupported here; copied %d entries (%d bytes)", total.entries, total.bytes)
	}
}

// tempName returns the temporary name for the entry called name. It has a fixed
// length, so that a name at the file system's limit still fits, and the same
// entry gets the same name, so that a later run finds what an earlier one left.
func tempName(name string) string {
	sum := sha256.Sum256([]byte(name))

	return tempPrefix + hex.EncodeToString(sum[:tempHashBytes])
}

// splitEntry returns the directory that holds entry, "." for the worktree's
// root, and the entry's name.
func splitEntry(entry string) (string, string) {
	dir, name := path.Split(strings.TrimSuffix(entry, "/"))

	dir = strings.TrimSuffix(dir, "/")
	if dir == "" {
		dir = "."
	}

	return dir, name
}

// clearLeftover removes what an earlier run that died left under the entry's
// temporary name. It looks only when every directory above the entry exists, so
// that a symlink above it is never followed.
func (trees roots) clearLeftover(entry string) error {
	for dir := range ancestors(entry) {
		kind, err := trees.kindOf(dir)
		if err != nil {
			return err
		}

		if kind != kindDir {
			return nil
		}
	}

	dir, name := splitEntry(entry)

	err := removeTree(trees.dst, path.Join(dir, tempName(name)))
	if err != nil {
		return fmt.Errorf("remove a leftover: %w", err)
	}

	return nil
}

// removeTree removes rel below root as RemoveAll does, also when a directory in
// it denies the owner write or search permission. The walk that writes an entry
// gives each directory its source's mode, such as the 0555 of a Go module cache,
// once the directory is full, so a walk that fails later leaves directories that
// RemoveAll can't empty.
func removeTree(root *os.Root, rel string) error {
	err := root.RemoveAll(rel)
	if !errors.Is(err, fs.ErrPermission) {
		return err //nolint:wrapcheck // The *os.PathError names rel, and callers add the step.
	}

	allowRemoval(root, rel)

	return root.RemoveAll(rel) //nolint:wrapcheck // As above.
}

// allowRemoval gives the owner write and search permission on rel and on every
// directory below it. It changes only what Lstat and the directory listing
// report as directories, so it follows no symlink. A directory it can't change
// or list is left for RemoveAll to report.
func allowRemoval(root *os.Root, rel string) {
	info, err := root.Lstat(rel)
	if err != nil || !info.IsDir() {
		return
	}

	err = root.Chmod(rel, info.Mode().Perm()|ownerRWX)
	if err != nil {
		return
	}

	entries, err := fs.ReadDir(root.FS(), rel)
	if err != nil {
		return
	}

	for _, entry := range entries {
		if entry.IsDir() {
			allowRemoval(root, path.Join(rel, entry.Name()))
		}
	}
}

// ancestors yields the directories above entry, shortest first, in the form
// that git lists a directory: with a trailing slash.
func ancestors(entry string) iter.Seq[string] {
	return func(yield func(string) bool) {
		trimmed := strings.TrimSuffix(entry, "/")

		for i := range len(trimmed) {
			if trimmed[i] == '/' && !yield(trimmed[:i+1]) {
				return
			}
		}
	}
}

// under reports whether a directory of set is above entry.
func under(entry string, set map[string]bool) bool {
	for dir := range ancestors(entry) {
		if set[dir] {
			return true
		}
	}

	return false
}

// selectEntries returns what the include file selects, sorted, from the two
// listings of "git ls-files --others --ignored --directory": ignored is what
// git ignores and listed is what the include file matches. A directory that is
// wholly ignored is one entry.
//
// An entry of one listing is selected if the other has it or a directory above
// it: a file that is ignored and in a listed directory, or a listed file in an
// ignored directory. Of nested entries, only the topmost stays.
func selectEntries(ignored, listed []byte) []string {
	inIgnored := recordSet(ignored)
	inListed := recordSet(listed)
	selected := map[string]bool{}

	for entry := range inIgnored {
		if inListed[entry] || under(entry, inListed) {
			selected[entry] = true
		}
	}

	for entry := range inListed {
		if inIgnored[entry] || under(entry, inIgnored) {
			selected[entry] = true
		}
	}

	var entries []string

	for entry := range selected {
		if !under(entry, selected) {
			entries = append(entries, entry)
		}
	}

	slices.Sort(entries)

	return entries
}

// recordSet returns the records of NUL-terminated output.
func recordSet(out []byte) map[string]bool {
	set := map[string]bool{}

	for rec := range splitNUL(out) {
		set[string(rec)] = true
	}

	return set
}

// outsideWorktrees drops the entries that contain or lie inside one of the
// worktrees at others, so that an ignored directory holding worktrees, such as
// ".claude/", never gets copied into one of them. root is the source's root, the
// entries' base.
//
// Only a worktree inside root can contain or hold an entry. One that encloses
// root, such as the main worktree around a linked one at ".claude/worktrees/x",
// would hold every entry, so it is left out of the comparison.
//
// Paths are compared as files as well as by their text: git lists a worktree
// under the spelling it was added with, which can differ from the entry's in
// case on a case-insensitive file system, in Unicode normalization, or by a
// symlink. A stat of a worktree's path that fails for a reason other than a
// missing path fails closed: no entry stays, and the error says why. A stat of
// an entry that fails the same way drops that entry alone, without a report.
func outsideWorktrees(entries []string, root string, others []string) ([]string, error) {
	rootInfo, err := os.Stat(root)
	if err != nil {
		return nil, fmt.Errorf("compare worktree paths: %w", err)
	}

	var inside []worktreePath

	for _, other := range others {
		files, err := statPath(other, nil, os.Stat)
		if err != nil {
			return nil, err
		}

		if within(other, root) || files.encloses(rootInfo) {
			inside = append(inside, worktreePath{text: other, files: files})
		}
	}

	if len(inside) == 0 {
		return entries, nil
	}

	return slices.DeleteFunc(entries, func(entry string) bool {
		abs := filepath.Join(root, entry)

		// A symlink entry is copied as itself, so nothing follows it.
		entryFiles, err := statPath(abs, rootInfo, os.Lstat)
		if err != nil {
			return true
		}

		return slices.ContainsFunc(inside, func(worktree worktreePath) bool {
			return within(abs, worktree.text) || within(worktree.text, abs) || worktree.files.overlaps(entryFiles)
		})
	}), nil
}

// worktreePath is a worktree's path, as git lists it, and the files of it.
type worktreePath struct {
	text  string
	files pathFiles
}

// pathFiles are the files that a path leads through: the one that it names,
// nil when it is missing, and the directories above it that exist, nearest
// first, with the named file first when it exists.
type pathFiles struct {
	self os.FileInfo
	all  []os.FileInfo
}

// statPath returns the files of path with stat. It stops before the file stop,
// if that isn't nil. A missing path is left out, and any other error fails.
func statPath(path string, stop os.FileInfo, stat func(string) (os.FileInfo, error)) (pathFiles, error) {
	var files pathFiles

	for current := path; ; {
		info, err := stat(current)

		switch {
		case err == nil && stop != nil && os.SameFile(info, stop):
			return files, nil
		case err == nil:
			files.all = append(files.all, info)

			if current == path {
				files.self = info
			}
		case !errors.Is(err, fs.ErrNotExist):
			return pathFiles{self: nil, all: nil}, fmt.Errorf("compare worktree paths: %w", err)
		}

		parent := filepath.Dir(current)
		if parent == current {
			return files, nil
		}

		current = parent
	}
}

// encloses reports whether dir is the file of the path or of a directory above
// it.
func (files pathFiles) encloses(dir os.FileInfo) bool {
	return slices.ContainsFunc(files.all, func(info os.FileInfo) bool { return os.SameFile(info, dir) })
}

// overlaps reports whether one of the two paths is the other or lies inside it.
func (files pathFiles) overlaps(other pathFiles) bool {
	return other.self != nil && files.encloses(other.self) ||
		files.self != nil && other.encloses(files.self)
}

// within reports whether sub is dir or lies below it.
func within(sub, dir string) bool {
	return sub == dir || strings.HasPrefix(sub, dir+string(filepath.Separator))
}

// trackedPaths holds the paths that an index tracks and the directories above
// them, the directories with a trailing slash.
type trackedPaths map[string]bool

func (t trackedPaths) has(entry string) bool { return t[entry] }

// add records the paths of the output of "git ls-files -z".
func (t trackedPaths) add(out []byte) {
	for rec := range splitNUL(out) {
		file := string(rec)
		t[file] = true

		for dir := range ancestors(file) {
			t[dir] = true
		}
	}
}

// fileKind is what a path holds in the target.
type fileKind int

const (
	kindNone  fileKind = iota // nothing
	kindDir                   // a directory
	kindOther                 // anything else, a symlink to a directory included
)

// kindOf reports what the target holds at where, a path as git lists it. It
// never follows a symlink at where. decide asks about a path only once everything
// above it is a real directory, so no symlink above it is followed either.
func (trees roots) kindOf(where string) (fileKind, error) {
	info, err := trees.dst.Lstat(strings.TrimSuffix(where, "/"))

	switch {
	case errors.Is(err, fs.ErrNotExist):
		return kindNone, nil
	case err != nil:
		return kindNone, fmt.Errorf("check the target: %w", err)
	case info.IsDir():
		return kindDir, nil
	default:
		return kindOther, nil
	}
}

// verdict says whether to place an entry, and why not.
type verdict struct {
	place  bool
	reason string
}

func placed() verdict { return verdict{place: true, reason: ""} }

func skipFor(reason string) verdict { return verdict{place: false, reason: reason} }

// undecided is the verdict that comes with an error or with "not settled yet".
func undecided() verdict { return verdict{place: false, reason: ""} }

// decide applies the placement rule to entry, as git lists it, for a target
// whose files kindOf reports and whose index, and the source's, track the paths
// that isTracked reports. Nothing is ever replaced.
//
//   - The destination exists, whatever it is: skip. That includes a directory
//     such as a "vendor/" that the target's commit tracks a file in.
//   - A directory above it is not a directory: skip.
//   - Directories above it are missing: skip if the topmost missing one holds
//     tracked files, and otherwise place the entry and create them. A tracked
//     one is outside a sparse checkout's cone or absent from the target's commit,
//     and creating it would leave a directory skeleton.
//   - The destination is missing but tracked, which is what skip-worktree does:
//     skip.
func decide(entry string, isTracked func(string) bool, kindOf func(string) (fileKind, error)) (verdict, error) {
	above, settled, err := decideAbove(entry, isTracked, kindOf)
	if err != nil || settled {
		return above, err
	}

	kind, err := kindOf(entry)
	if err != nil {
		return undecided(), err
	}

	switch {
	case kind != kindNone:
		return skipFor("destination exists"), nil
	case isTracked(entry):
		return skipFor(entry + " is tracked"), nil
	default:
		return placed(), nil
	}
}

// decideAbove applies the rules for the directories above entry. settled says
// whether they decide the entry, which is not so when they all exist.
func decideAbove(
	entry string, isTracked func(string) bool, kindOf func(string) (fileKind, error),
) (verdict, bool, error) {
	for dir := range ancestors(entry) {
		kind, err := kindOf(dir)
		if err != nil {
			return undecided(), false, err
		}

		switch kind {
		case kindDir:
			continue
		case kindOther:
			return skipFor(strings.TrimSuffix(dir, "/") + " is not a directory"), true, nil
		case kindNone:
			if isTracked(dir) {
				return skipFor(dir + " is tracked"), true, nil
			}

			return placed(), true, nil
		}
	}

	return undecided(), false, nil
}
