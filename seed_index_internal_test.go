//go:build !windows

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// traceTo makes every git command that the fixture runs from now on, and every
// seeder made after this call, write trace2 events to the returned file.
func (fix *seedFixture) traceTo() string {
	fix.t.Helper()

	path := filepath.Join(filepath.Dir(fix.repo), "trace.json")
	fix.runner.env = append(slices.Clone(fix.runner.env), "GIT_TRACE2_EVENT="+path)

	return path
}

// gitCommands returns the arguments of every git process that the trace file
// records, from the subcommand on, in the order they started.
func gitCommands(t *testing.T, path string) []string {
	t.Helper()

	data, err := os.ReadFile(path) //nolint:gosec // The test's own trace file.
	if err != nil {
		t.Fatal(err)
	}

	var cmds []string

	for line := range bytes.Lines(data) {
		var event struct {
			Event string   `json:"event"`
			Argv  []string `json:"argv"`
		}

		err = json.Unmarshal(line, &event)
		if err != nil {
			t.Fatalf("trace line %q: %v", line, err)
		}

		if event.Event == "start" && len(event.Argv) > 1 {
			cmds = append(cmds, strings.Join(event.Argv[1:], " "))
		}
	}

	return cmds
}

// readsIndexWithGit is the beginning of the arguments of the check that has git
// read the index that was written.
const readsIndexWithGit = "ls-files -s --debug"

// count returns how often cmds has a command that starts with the words of cmd.
func count(cmds []string, cmd string) int {
	return len(slices.DeleteFunc(slices.Clone(cmds), func(c string) bool {
		return c != cmd && !strings.HasPrefix(c, cmd+" ")
	}))
}

// indexFile returns the path of the new worktree's index.
func (fix *seedFixture) indexFile() string {
	fix.t.Helper()

	out, err := fix.runner.inWorktree(fix.wt).
		query(fix.t.Context(), "rev-parse", "--path-format=absolute", "--git-path", "index")
	if err != nil {
		fix.t.Fatal(err)
	}

	return strings.TrimSpace(string(out))
}

// index reads and parses the new worktree's index.
func (fix *seedFixture) index() *index {
	fix.t.Helper()

	data, err := os.ReadFile(fix.indexFile())
	if err != nil {
		fix.t.Fatal(err)
	}

	parsed, err := parseIndex(data, len(fix.oid)/2)
	if err != nil {
		fix.t.Fatal(err)
	}

	return parsed
}

// entry returns the number of the entry of the path rel.
func (ix *index) entry(t *testing.T, rel string) int {
	t.Helper()

	num := slices.IndexFunc(ix.entries, func(e cacheEntry) bool { return string(e.name) == rel })
	if num < 0 {
		t.Fatalf("the index has no entry for %s", rel)
	}

	return num
}

// assertRecorded checks that the index of the new worktree holds, for each file,
// the stat that the file in the worktree has now.
func assertRecorded(t *testing.T, fix *seedFixture, files []string) {
	t.Helper()

	parsed := fix.index()

	for _, rel := range files {
		stat := lstatOf(t, filepath.Join(fix.wt, rel))

		if got, want := parsed.statAt(parsed.entry(t, rel)), statDataOf(&stat); got != want {
			t.Errorf("%s: the index has the stat %+v, the file has %+v", rel, got, want)
		}
	}
}

// eligibleFiles are the files that eligibleSetup makes, sorted.
func eligibleFiles() []string {
	return []string{fileNone, fileOK, fileExe, fileDeep}
}

// eligibleSeedFiles are the files that eligibleSetup makes, as seeding lists them.
func eligibleSeedFiles() []seedFile {
	return []seedFile{
		{path: fileNone, size: 0, oid: nil, exec: false, crlfForm: false},
		{path: fileOK, size: 3, oid: nil, exec: false, crlfForm: false},
		{path: fileExe, size: 10, oid: nil, exec: true, crlfForm: false},
		{path: fileDeep, size: 7, oid: nil, exec: false, crlfForm: false},
	}
}

// seedWith seeds the fixture's new worktree and checks the usual: no error, and
// the files of eligibleSetup cloned.
func seedWith(t *testing.T, fix *seedFixture) *seeder {
	t.Helper()

	seed := fix.seeder()

	cloned, err := seed.seed(t.Context(), fix.oid)
	if err != nil {
		t.Fatal(err)
	}

	if want := eligibleFiles(); !slices.Equal(cloned, want) {
		t.Fatalf("cloned = %q, want %q", cloned, want)
	}

	return seed
}

// formatCase is a repository format that the patch must handle.
type formatCase struct {
	name   string
	init   []string
	config []string
	// version is the index version that the settings give a new index.
	version uint32
	// zeroSum says that the trailer of the index is all zero.
	zeroSum bool
}

func formatCases() []formatCase {
	return []formatCase{
		{name: "v2", init: nil, config: nil, version: 2, zeroSum: false},
		{name: "v4", init: nil, config: []string{keyIndexVersion, "4"}, version: 4, zeroSum: false},
		{name: "sha256", init: []string{initSHA256}, config: nil, version: 2, zeroSum: false},
		{name: "skipHash", init: nil, config: []string{keySkipHash, settingTrue}, version: 2, zeroSum: true},
		{
			name: "sha256 v4 skipHash", init: []string{initSHA256},
			config: []string{keyIndexVersion, "4", keySkipHash, settingTrue}, version: 4, zeroSum: true,
		},
	}
}

// TestSeedPatchesTheIndex checks the default path: the clones are verified and
// recorded in the index that read-tree wrote, and git's refresh never runs.
func TestSeedPatchesTheIndex(t *testing.T) {
	t.Parallel()

	for _, tcase := range formatCases() {
		t.Run(tcase.name, func(t *testing.T) {
			t.Parallel()

			fix := newSeedFixtureWith(t, tcase.init, eligibleSetup, tcase.config...)
			trace := fix.traceTo()

			seed := seedWith(t, fix)

			assertPatched(t, trace, seed)

			// Where a directory clone is possible, some files come with one: those are
			// verified too.
			if runtime.GOOS == "darwin" && seed.inTops == 0 {
				t.Error("no clone came with a directory clone")
			}

			assertRecorded(t, fix, eligibleFiles())
			assertIndexFormat(t, fix, tcase)
			assertGitAccepts(t, fix)
		})
	}
}

// assertPatched checks that the last seed patched the index and that git's refresh
// never ran: the patch succeeded, and the trace has one read-tree, git's check of
// the index and no update-index.
func assertPatched(t *testing.T, trace string, seed *seeder) {
	t.Helper()

	cmds := gitCommands(t, trace)
	if count(cmds, "update-index") != 0 || count(cmds, "read-tree") != 1 || count(cmds, readsIndexWithGit) != 1 {
		t.Errorf("git ran %q: want one read-tree, one %s and no update-index", cmds, readsIndexWithGit)
	}

	if seed.outcome != nil {
		t.Errorf("outcome = %v, want the patch to have succeeded", seed.outcome)
	}
}

// TestSeedMarksAssumeValidUnderIgnoreStat: checkout marks the entries that it writes
// assume-valid under core.ignoreStat, so the patch marks the entries that it
// records, in every index format, and no others. Git reads the bit ("ls-files -v"
// prints it as "h"), and the seeder's own check expects it.
func TestSeedMarksAssumeValidUnderIgnoreStat(t *testing.T) {
	t.Parallel()

	for _, tcase := range formatCases() {
		t.Run(tcase.name, func(t *testing.T) {
			t.Parallel()

			fix := newSeedFixtureWith(t, tcase.init, func(fix *seedFixture) {
				eligibleSetup(fix)
				fix.put(untouched, "untouched\n", 0o600)
			}, tcase.config...)

			// After the source's files are added: under the setting, git would mark
			// them assume-valid in the source too, and seeding leaves those to git.
			fix.git("config", "core.ignoreStat", settingTrue)

			trace := fix.traceTo()
			seed := fix.seeder()

			cloned, err := seed.seed(t.Context(), fix.oid)
			if err != nil {
				t.Fatal(err)
			}

			if want := eligibleFiles(); !slices.Equal(cloned, want) {
				t.Fatalf("cloned = %q, want %q", cloned, want)
			}

			assertPatched(t, trace, seed)
			assertRecorded(t, fix, cloned)

			parsed := fix.index()
			for _, entry := range parsed.entries {
				name := string(entry.name)
				if got, want := entry.flags&flagValid != 0, slices.Contains(cloned, name); got != want {
					t.Errorf("%s: assume-valid bit = %v, want %v", name, got, want)
				}
			}

			tags := fix.tags()
			for _, name := range append(eligibleFiles(), untouched) {
				if got, want := tags[name], map[bool]string{true: "h", false: "H"}[slices.Contains(cloned, name)]; got != want {
					t.Errorf("ls-files -v tags %s as %q, want %q", name, got, want)
				}
			}

			assertWorktreeIsRight(t, fix, cloned)
		})
	}
}

// tags returns the tag that "git ls-files -v" prints for each path of the new
// worktree's index: "h" for an assume-valid entry and "H" for a cached one.
func (fix *seedFixture) tags() map[string]string {
	fix.t.Helper()

	out, err := fix.runner.inWorktree(fix.wt).query(fix.t.Context(), "ls-files", "-v", "-z")
	if err != nil {
		fix.t.Fatal(err)
	}

	tags := map[string]string{}

	for rec := range splitNUL(out) {
		tag, name, _ := strings.Cut(string(rec), " ")
		tags[name] = tag
	}

	return tags
}

// assertGitAccepts checks that git has nothing left to write for the clones, and
// accepts the index: fsck reads it with its trailer, and diff-index says that it
// equals the commit. The seeder checks the index itself; this is the test's own
// view.
func assertGitAccepts(t *testing.T, fix *seedFixture) {
	t.Helper()

	if left := fix.uncloned(); len(left) != 0 {
		t.Errorf("git still has to write %q", left)
	}

	inside := fix.runner.inWorktree(fix.wt)

	for _, args := range [][]string{{"fsck", "--no-dangling"}, {"diff-index", "--cached", "--quiet", fix.oid}} {
		_, err := inside.query(t.Context(), args...)
		if err != nil {
			t.Errorf("git %s: %v", args[0], err)
		}
	}
}

// assertIndexFormat checks that the new worktree's index is in the format that the
// case sets up, and that its trailer is valid or zero.
func assertIndexFormat(t *testing.T, fix *seedFixture, tcase formatCase) {
	t.Helper()

	parsed := fix.index()

	if parsed.version != tcase.version || parsed.zeroSum != tcase.zeroSum || parsed.checkTrailer() != nil {
		t.Errorf("index version %d (want %d), zero trailer %v (want %v), trailer error %v",
			parsed.version, tcase.version, parsed.zeroSum, tcase.zeroSum, parsed.checkTrailer())
	}
}

// TestSeedKillSwitch turns the patch off with the configuration, and git's
// refresh records the clones as before.
func TestSeedKillSwitch(t *testing.T) {
	t.Parallel()

	for _, value := range []string{"false", "no", "off", "0"} {
		t.Run(value, func(t *testing.T) {
			t.Parallel()

			fix := newSeedFixture(t, eligibleSetup, patchConfigKey, value)
			trace := fix.traceTo()

			seedWith(t, fix)

			cmds := gitCommands(t, trace)
			if count(cmds, "update-index") != 1 || count(cmds, readsIndexWithGit) != 0 {
				t.Errorf("git ran %q: want the refresh and no %s", cmds, readsIndexWithGit)
			}

			assertRecorded(t, fix, eligibleFiles())

			if left := fix.uncloned(); len(left) != 0 {
				t.Errorf("git still has to write %q", left)
			}
		})
	}
}

// TestSeedKillSwitchFromTheCommandLine sets the switch the way "git -c" does:
// through the environment that every git command inherits.
func TestSeedKillSwitchFromTheCommandLine(t *testing.T) {
	t.Parallel()

	fix := newSeedFixture(t, eligibleSetup)
	fix.runner.env = append(slices.Clone(fix.runner.env), "GIT_CONFIG_PARAMETERS='coworktree.patchIndex'='false'")
	trace := fix.traceTo()

	seedWith(t, fix)

	if cmds := gitCommands(t, trace); count(cmds, "update-index") != 1 {
		t.Errorf("git ran %q, want the refresh", cmds)
	}
}

// skipCase is an index that patchIndex must leave alone.
type skipCase struct {
	name string
	// prepare changes the index file, and returns the object ID to pass.
	prepare func(t *testing.T, fix *seedFixture, index string) string
	// locked says that prepare left an index.lock that belongs to someone else.
	locked bool
}

// foreignLock is what a running git would have put in index.lock.
const foreignLock = "someone else's lock"

// editIndexFile replaces the bytes of the index file with what edit makes of them.
func editIndexFile(t *testing.T, index string, edit func(data []byte) []byte) {
	t.Helper()

	data, err := os.ReadFile(index) //nolint:gosec // The test's own index.
	if err != nil {
		t.Fatal(err)
	}

	err = os.WriteFile(index, edit(data), 0o600)
	if err != nil {
		t.Fatal(err)
	}
}

func skipCases() []skipCase {
	keep := func(fix *seedFixture) string { return fix.oid }

	return []skipCase{
		{"object ID of an unknown length", func(_ *testing.T, fix *seedFixture, _ string) string {
			return fix.oid[:39]
		}, false},
		{"no index", func(t *testing.T, fix *seedFixture, index string) string {
			t.Helper()
			removeFile(t, index)

			return keep(fix)
		}, false},
		{"not an index", func(t *testing.T, fix *seedFixture, index string) string {
			t.Helper()
			writeFile(t, index, "this is no index file")

			return keep(fix)
		}, false},
		{"split index", func(t *testing.T, fix *seedFixture, _ string) string {
			t.Helper()

			_, err := fix.runner.inWorktree(fix.wt).query(t.Context(), "update-index", "--split-index")
			if err != nil {
				t.Fatal(err)
			}

			return keep(fix)
		}, false},
		{"sparse index", func(t *testing.T, fix *seedFixture, index string) string {
			t.Helper()
			editIndexFile(t, index, func(data []byte) []byte { return withExtension(data, "sdir", nil) })

			return keep(fix)
		}, false},
		{"index.lock exists", func(t *testing.T, fix *seedFixture, index string) string {
			t.Helper()
			writeFile(t, index+".lock", foreignLock)

			return keep(fix)
		}, true},
	}
}

// TestPatchIndexSkips calls the patch where it can't apply, and checks that it
// leaves the index and the lock alone and says that it did nothing.
func TestPatchIndexSkips(t *testing.T) {
	t.Parallel()

	for _, tcase := range skipCases() {
		t.Run(tcase.name, func(t *testing.T) {
			t.Parallel()

			fix := newSeedFixture(t, eligibleSetup, patchConfigKey, "false")
			seed := seedWith(t, fix)
			index := fix.indexFile()
			oid := tcase.prepare(t, fix, index)

			before, readErr := os.ReadFile(index) //nolint:gosec // The test's own index.
			_, err := seed.patchIndex(t.Context(), oid, patchConfig(index), eligibleSeedFiles())

			if !errors.Is(err, errPatchSkipped) {
				t.Errorf("patchIndex = %v, want errPatchSkipped", err)
			}

			after, afterErr := os.ReadFile(index) //nolint:gosec // The test's own index.
			if !bytes.Equal(before, after) || (readErr == nil) != (afterErr == nil) {
				t.Error("patchIndex changed the index it skipped")
			}

			assertLock(t, index, tcase.locked)
		})
	}
}

// patchConfig returns the configuration that makes patchIndex patch the index at
// path, with core.ignoreStat off.
func patchConfig(path string) seedConfig {
	return seedConfig{
		sparse: false, ignoreCase: false, autocrlf: false, eol: "",
		patchIndex: true, index: path, ignoreStat: false,
	}
}

// assertLock checks that index.lock is the foreign lock if locked, and is absent
// otherwise.
func assertLock(t *testing.T, index string, locked bool) {
	t.Helper()

	lock, err := os.ReadFile(index + ".lock") //nolint:gosec // The test's own index.

	switch {
	case locked && (err != nil || string(lock) != foreignLock):
		t.Errorf("the lock of another process is now %q (%v), want it untouched", lock, err)
	case !locked && err == nil:
		t.Error("patchIndex left an index.lock behind")
	}
}

func removeFile(t *testing.T, path string) {
	t.Helper()

	err := os.Remove(path)
	if err != nil {
		t.Fatal(err)
	}
}

// untouched is a tracked file that no clone covers: it is private, so seeding
// leaves it to git.
const untouched = "untouched.txt"

// corruptFixture is a fixture whose commit has the untouched file.
func corruptFixture(t *testing.T) *seedFixture {
	t.Helper()

	return newSeedFixture(t, func(fix *seedFixture) {
		eligibleSetup(fix)
		fix.put(untouched, "untouched\n", 0o600)
	})
}

// corruption changes the index file right after it is written, and says which of
// the two checks must catch it: the read-back of the file, which compares it with
// the bytes that were written, and git's reading of it (ls-files --debug).
type corruption struct {
	name string
	// apply changes the file at path. It may change written, the index that the
	// read-back compares the file with, the same way.
	apply func(t *testing.T, path string, written *index)
	// readBack and lsFiles say which check must catch the corruption.
	readBack, lsFiles bool
}

// editFile reads the index file at path, lets edit change it, and writes the file
// again.
func editFile(t *testing.T, path string, hashLen int, edit func(file *index)) {
	t.Helper()

	data, err := os.ReadFile(path) //nolint:gosec // The test's own index.
	if err != nil {
		t.Fatal(err)
	}

	file, err := parseIndex(data, hashLen)
	if err != nil {
		t.Fatal(err)
	}

	edit(file)

	err = os.WriteFile(path, file.data, 0o600) //nolint:gosec // The test's own index.
	if err != nil {
		t.Fatal(err)
	}
}

// changeAfterSealing changes the index after seal, and writes those bytes with the
// trailer from before. The file equals what was written, so the read-back catches
// it only through the trailer. Git reads a stat that read-tree didn't leave in an
// entry that no clone covers, and the check by git catches it too.
func changeAfterSealing(t *testing.T, path string, written *index) {
	t.Helper()

	written.setStat(written.entry(t, untouched), synthStat(7))

	err := os.WriteFile(path, written.data, 0o600) //nolint:gosec // The test's own index.
	if err != nil {
		t.Fatal(err)
	}
}

func corruptions() []corruption {
	return []corruption{
		{"stat of a patched entry, trailer recomputed", func(t *testing.T, path string, written *index) {
			t.Helper()

			editFile(t, path, written.hashLen, func(file *index) {
				num := file.entry(t, fileOK)
				stat := file.statAt(num)
				stat.ino++
				stat.size++
				file.setStat(num, stat)
				file.seal()
			})
		}, true, true},
		{"stat of a patched entry, trailer stale", func(t *testing.T, path string, written *index) {
			t.Helper()

			editFile(t, path, written.hashLen, func(file *index) {
				num := file.entry(t, fileOK)
				stat := file.statAt(num)
				stat.mtimeSec ^= 0x10
				file.setStat(num, stat)
			})
		}, true, true},
		// Git reads the trailer only in fsck, so only the read-back can see this one.
		{"trailer", func(t *testing.T, path string, written *index) {
			t.Helper()

			editFile(t, path, written.hashLen, func(file *index) { file.data[len(file.data)-1] ^= 1 })
		}, true, false},
		{"object ID of an entry, trailer recomputed", func(t *testing.T, path string, written *index) {
			t.Helper()

			editFile(t, path, written.hashLen, func(file *index) {
				file.entries[file.entry(t, fileDeep)].oid[3] ^= 1
				file.seal()
			})
		}, true, true},
		{"stat of an entry that wasn't patched, trailer recomputed", func(t *testing.T, path string, written *index) {
			t.Helper()

			editFile(t, path, written.hashLen, func(file *index) {
				file.setStat(file.entry(t, untouched), synthStat(7))
				file.seal()
			})
		}, true, true},
		{"index changed after sealing", changeAfterSealing, true, true},
		// A mistake in the writer: the same wrong bytes in the file and in the index that
		// the read-back compares it with, as a wrong offset in setStat would give. The
		// file holds what was written, and its trailer matches; only git, which reads it
		// with its own parser, disagrees with the stat that the files had.
		{"stat of a patched entry, wrong in the writer", func(t *testing.T, path string, written *index) {
			t.Helper()

			num := written.entry(t, fileOK)
			stat := written.statAt(num)
			stat.ino++
			written.setStat(num, stat)
			written.seal()

			err := os.WriteFile(path, written.data, 0o600) //nolint:gosec // The test's own index.
			if err != nil {
				t.Fatal(err)
			}
		}, false, true},
	}
}

// TestSeedCatchesACorruptIndex corrupts the index right after it is written, and
// asks each check, on its own, whether it notices: the read-back and git's reading
// of the file. The two don't catch the same corruptions, and the log has the
// matrix. Whichever catches it, the seeder must fall back: read the tree again,
// refresh, and end with the right worktree.
func TestSeedCatchesACorruptIndex(t *testing.T) {
	t.Parallel()

	for _, tcase := range corruptions() {
		t.Run(tcase.name, func(t *testing.T) {
			t.Parallel()

			fix := corruptFixture(t)
			trace := fix.traceTo()
			seed := fix.seeder()

			var readBackCaught, lsFilesCaught bool

			seed.afterIndexWrite = func(path string, written *index, set *patchSet) {
				tcase.apply(t, path, written)

				readBackCaught = readBack(path, written) != nil
				lsFilesCaught = seed.lsFilesCheck(t.Context(), written, set) != nil
			}

			cloned, err := seed.seed(t.Context(), fix.oid)
			if err != nil {
				t.Fatal(err)
			}

			if want := eligibleFiles(); !slices.Equal(cloned, want) {
				t.Fatalf("cloned = %q, want %q", cloned, want)
			}

			t.Logf("read-back caught it: %v; ls-files --debug caught it: %v", readBackCaught, lsFilesCaught)

			if readBackCaught != tcase.readBack || lsFilesCaught != tcase.lsFiles {
				t.Errorf("read-back caught it: %v (want %v); ls-files caught it: %v (want %v)",
					readBackCaught, tcase.readBack, lsFilesCaught, tcase.lsFiles)
			}

			assertFellBack(t, seed, trace, tcase)
			assertRecorded(t, fix, cloned)
			assertWorktreeIsRight(t, fix, cloned)
		})
	}
}

// TestSeedCatchesAChangeToAnUnverifiedEntry: a clone fails verification, so the patch
// must leave its entry as read-tree wrote it. A bug that changes that entry in
// memory, with the assume-valid bit or a stat, gives an index that is consistent
// with itself: the read-back passes once the trailer is computed again. Only
// git's reading, compared with what read-tree wrote and not with the patched
// index, can catch it. core.ignoreStat is on, so that the patch sets the bit on the
// entries that it records.
func TestSeedCatchesAChangeToAnUnverifiedEntry(t *testing.T) {
	t.Parallel()

	changes := map[string]func(written *index, num int){
		"assume-valid bit": func(written *index, num int) { written.setAssumeValid(num) },
		"stat":             func(written *index, num int) { written.setStat(num, synthStat(9)) },
	}

	for name, change := range changes {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			fix := newSeedFixture(t, eligibleSetup)
			fix.git("config", "core.ignoreStat", settingTrue)

			trace := fix.traceTo()
			dst := filepath.Join(fix.wt, fileOK)
			calls := newCloneCalls(nil, func(_ int, name string) {
				if name == fileOK {
					writeFile(t, dst, "XX\n")
				}
			})
			seed := fix.serial(calls)

			var readBackCaught, lsFilesCaught bool

			seed.afterIndexWrite = func(path string, written *index, set *patchSet) {
				change(written, written.entry(t, fileOK))
				written.seal()

				err := os.WriteFile(path, written.data, 0o600) //nolint:gosec // The test's own index.
				if err != nil {
					t.Fatal(err)
				}

				readBackCaught = readBack(path, written) != nil
				lsFilesCaught = seed.lsFilesCheck(t.Context(), written, set) != nil
			}

			cloned, err := seed.seed(t.Context(), fix.oid)
			if err != nil {
				t.Fatal(err)
			}

			if want := eligibleFiles(); !slices.Equal(cloned, want) {
				t.Fatalf("cloned = %q, want %q", cloned, want)
			}

			if readBackCaught || !lsFilesCaught {
				t.Errorf("read-back caught it: %v (want false); ls-files caught it: %v (want true)",
					readBackCaught, lsFilesCaught)
			}

			assertFellBack(t, seed, trace, corruption{name: name, apply: nil, readBack: false, lsFiles: true})
			assertWorktreeIsRight(t, fix, cloned)
		})
	}
}

// assertFellBack checks that the seeder reported the first check that fails, in the
// order of the checks, and that it read the tree again and ran git's refresh.
func assertFellBack(t *testing.T, seed *seeder, trace string, tcase corruption) {
	t.Helper()

	want := checkLsFiles
	if tcase.readBack {
		want = checkReadBack
	}

	failed, isCheck := errors.AsType[*checkError](seed.outcome)
	if !isCheck || failed.check != want {
		t.Errorf("outcome = %v, want the %s check to have failed", seed.outcome, want)
	}

	cmds := gitCommands(t, trace)
	if count(cmds, "read-tree") != 2 || count(cmds, "update-index") != 1 {
		t.Errorf("git ran %q, want read-tree twice and the refresh", cmds)
	}
}

// assertWorktreeIsRight runs the reset that "add" ends with and checks the files
// of the worktree against the source's: same bytes, and the index and the files
// agree.
func assertWorktreeIsRight(t *testing.T, fix *seedFixture, files []string) {
	t.Helper()

	inside := fix.runner.inWorktree(fix.wt)

	_, err := inside.query(t.Context(), "reset", "--hard", "--quiet")
	if err != nil {
		t.Fatal(err)
	}

	for _, rel := range files {
		want, err := os.ReadFile(filepath.Join(fix.repo, rel)) //nolint:gosec // The test's own file.
		if err != nil {
			t.Fatal(err)
		}

		got, err := os.ReadFile(filepath.Join(fix.wt, rel)) //nolint:gosec // The test's own file.
		if err != nil || !bytes.Equal(got, want) {
			t.Errorf("%s = %q (%v), want %q", rel, got, err, want)
		}
	}

	status, err := inside.query(t.Context(), "status", "--porcelain")
	if err != nil || len(status) != 0 {
		t.Errorf("git status = %q (%v), want a clean worktree", status, err)
	}
}

// TestResetRewritesAFileWithCorruptStat shows what the reset that ends "add" does
// with a stat that no check caught: the entry doesn't match the file, so git
// writes the file again, with the right bytes, and leaves the others alone.
func TestResetRewritesAFileWithCorruptStat(t *testing.T) {
	t.Parallel()

	fix := newSeedFixture(t, eligibleSetup, patchConfigKey, "false")
	seedWith(t, fix)

	parsed := fix.index()
	num := parsed.entry(t, fileOK)
	stat := parsed.statAt(num)
	stat.ino++
	parsed.setStat(num, stat)
	parsed.seal()

	err := os.WriteFile(fix.indexFile(), parsed.data, 0o600)
	if err != nil {
		t.Fatal(err)
	}

	before := map[string]uint64{}

	for _, rel := range eligibleFiles() {
		stat := lstatOf(t, filepath.Join(fix.wt, rel))
		before[rel] = stat.Ino
	}

	assertWorktreeIsRight(t, fix, eligibleFiles())

	for _, rel := range eligibleFiles() {
		stat := lstatOf(t, filepath.Join(fix.wt, rel))
		if rewritten := stat.Ino != before[rel]; rewritten != (rel == fileOK) {
			t.Errorf("%s: rewritten = %v, want %v", rel, rewritten, rel == fileOK)
		}
	}
}

// TestSeedLeavesAChangedCloneUnpatched changes a clone after it was made, and
// before it is verified, to bytes of the same size: nothing else tells it apart.
// The hash does, so the entry keeps the zero stat, and the reset rewrites it.
func TestSeedLeavesAChangedCloneUnpatched(t *testing.T) {
	t.Parallel()

	fix := newSeedFixture(t, eligibleSetup)
	dst := filepath.Join(fix.wt, fileOK)
	calls := newCloneCalls(nil, func(_ int, name string) {
		if name == fileOK {
			writeFile(t, dst, "XX\n")
		}
	})

	seed := fix.serial(calls)

	cloned, err := seed.seed(t.Context(), fix.oid)
	if err != nil {
		t.Fatal(err)
	}

	if want := eligibleFiles(); !slices.Equal(cloned, want) {
		t.Fatalf("cloned = %q, want %q", cloned, want)
	}

	if seed.outcome != nil {
		t.Errorf("outcome = %v, want the other clones to be patched", seed.outcome)
	}

	var none statData

	parsed := fix.index()
	if got := parsed.statAt(parsed.entry(t, fileOK)); got != none {
		t.Errorf("the changed clone has the stat %+v, want none", got)
	}

	assertRecorded(t, fix, []string{fileNone, fileExe, fileDeep})

	if left := fix.uncloned(); !slices.Equal(left, []string{fileOK}) {
		t.Errorf("git still has to write %q, want only %s", left, fileOK)
	}

	assertWorktreeIsRight(t, fix, eligibleFiles())
}

// bigName is a tracked file well over the core.bigFileThreshold that the fixture sets.
const bigName = "big.bin"

// bigFixture commits eligibleSetup's files and a 2 MiB file, with
// core.bigFileThreshold at 64 KiB. The files' mtimes are an hour old: a clone with
// the source's mtime must not be racy against the new index, which git would then
// hash again whatever the index says.
func bigFixture(t *testing.T) *seedFixture {
	t.Helper()

	return newSeedFixture(t, func(fix *seedFixture) {
		eligibleSetup(fix)
		fix.put(bigName, strings.Repeat("0123456789abcdef", 1<<17), 0o644)

		past := time.Now().Add(-time.Hour)
		for _, rel := range append(eligibleFiles(), bigName) {
			err := os.Chtimes(filepath.Join(fix.repo, rel), past, past)
			if err != nil {
				t.Fatal(err)
			}
		}
	}, "core.bigFileThreshold", "64k")
}

// scannedByStatus runs "git status" in the new worktree and returns how many files
// its refresh scanned, which are the entries whose stat didn't match.
func scannedByStatus(t *testing.T, fix *seedFixture) string {
	t.Helper()

	trace := filepath.Join(filepath.Dir(fix.repo), "status.json")
	inside := fix.runner.inWorktree(fix.wt)
	inside.env = append(inside.env, "GIT_TRACE2_EVENT="+trace)

	_, err := inside.query(t.Context(), "status", "--porcelain")
	if err != nil {
		t.Fatal(err)
	}

	defer removeFile(t, trace)

	return traceValue(t, trace, "refresh/sum_scan")
}

// TestSeedBigFileIsVerifiedAndNotHashedAgain: the patch records a tracked file
// well over core.bigFileThreshold, and the first "git status" then scans nothing.
// The patch must have run: with the refresh, git hashes the file too, and the
// status would scan nothing as well. TestVerifyStreamsFiles shows that the hash
// reads a file in a stream.
func TestSeedBigFileIsVerifiedAndNotHashedAgain(t *testing.T) {
	t.Parallel()

	fix := bigFixture(t)
	trace := fix.traceTo()
	seed := fix.seeder()

	cloned, err := seed.seed(t.Context(), fix.oid)
	if err != nil {
		t.Fatal(err)
	}

	if !slices.Contains(cloned, bigName) {
		t.Fatalf("cloned = %q, want it to hold %s", cloned, bigName)
	}

	assertPatched(t, trace, seed)

	assertRecorded(t, fix, cloned)

	if left := fix.uncloned(); len(left) != 0 {
		t.Errorf("git still has to write %q", left)
	}

	indexBefore, err := os.ReadFile(fix.indexFile())
	if err != nil {
		t.Fatal(err)
	}

	if got := scannedByStatus(t, fix); got != "0" {
		t.Errorf("the first git status scanned %s files, want none", got)
	}

	indexAfter, err := os.ReadFile(fix.indexFile())
	if err != nil || !bytes.Equal(indexBefore, indexAfter) {
		t.Errorf("the first git status wrote the index (%v), so it refreshed an entry", err)
	}

	// The control: with the stat cleared, the same status has files to scan.
	_, err = fix.runner.inWorktree(fix.wt).query(t.Context(), "read-tree", fix.oid)
	if err != nil {
		t.Fatal(err)
	}

	if got := scannedByStatus(t, fix); got == "0" {
		t.Error("git status scanned no file after the stat was cleared: the check above measures nothing")
	}
}

// traceValue returns the value of the first trace2 data event with the key.
func traceValue(t *testing.T, path, key string) string {
	t.Helper()

	data, err := os.ReadFile(path) //nolint:gosec // The test's own file.
	if err != nil {
		t.Fatal(err)
	}

	for line := range bytes.Lines(data) {
		var event struct {
			Event string `json:"event"`
			Key   string `json:"key"`
			Value string `json:"value"`
		}

		err = json.Unmarshal(line, &event)
		if err != nil {
			t.Fatalf("trace line %q: %v", line, err)
		}

		if event.Event == "data" && event.Key == key {
			return event.Value
		}
	}

	t.Fatalf("the trace has no %s", key)

	return ""
}

// TestSeedWritesNothingAfterCancel cancels seeding just before the index would be
// written. The caller removes the worktree next, so the index must be as read-tree
// left it, with no lock.
func TestSeedWritesNothingAfterCancel(t *testing.T) {
	t.Parallel()

	fix := newSeedFixture(t, eligibleSetup)
	ctx, cancel := context.WithCancelCause(t.Context())
	seed := fix.seeder()

	var before []byte

	seed.beforeIndexWrite = func(path string) {
		data, err := os.ReadFile(path) //nolint:gosec // The test's own file.
		if err != nil {
			t.Error(err)
		}

		before = data

		cancel(errCanceled)
	}

	_, err := seed.seed(ctx, fix.oid)
	if !errors.Is(err, errCanceled) {
		t.Errorf("seed error = %v, want the cause of the cancellation", err)
	}

	after, readErr := os.ReadFile(fix.indexFile())
	if readErr != nil || !bytes.Equal(before, after) {
		t.Errorf("the index changed after the cancellation (%v)", readErr)
	}

	_, statErr := os.Lstat(fix.indexFile() + ".lock")
	if !errors.Is(statErr, os.ErrNotExist) {
		t.Errorf("index.lock exists after the cancellation (%v)", statErr)
	}
}

func TestLockIndexIsExclusive(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "index")

	lock, err := lockIndex(path)
	if err != nil {
		t.Fatal(err)
	}

	_, err = lockIndex(path)
	if !errors.Is(err, os.ErrExist) {
		t.Errorf("a second lock = %v, want one that wraps ErrExist", err)
	}

	lock.release()

	_, err = os.Lstat(path + ".lock")
	if !errors.Is(err, os.ErrNotExist) {
		t.Errorf("index.lock remains after release (%v)", err)
	}

	lock, err = lockIndex(path)
	if err != nil {
		t.Fatalf("lock after release: %v", err)
	}

	lock.release()
}

func TestLockIndexCommit(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "index")

	lock, err := lockIndex(path)
	if err != nil {
		t.Fatal(err)
	}

	err = lock.commit([]byte("data"))
	if err != nil {
		t.Fatal(err)
	}

	got, err := os.ReadFile(path) //nolint:gosec // The test's own file.
	if err != nil || string(got) != "data" {
		t.Errorf("index = %q (%v), want the committed data", got, err)
	}

	_, err = os.Lstat(path + ".lock")
	if !errors.Is(err, os.ErrNotExist) {
		t.Errorf("index.lock remains after commit (%v)", err)
	}

	// The index gets the mode that git gives it: 0666 less the umask.
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	if want := permFile &^ umaskOf(t); info.Mode().Perm() != want {
		t.Errorf("index mode = %v, want %v", info.Mode().Perm(), want)
	}
}
