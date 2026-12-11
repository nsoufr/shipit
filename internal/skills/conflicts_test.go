package skills

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// asker answers conflicts in order and records each question it was asked.
type asker struct {
	answers []Decision
	asked   []SkillConflict
	before  func(SkillConflict)
}

func (a *asker) ask(_ context.Context, c SkillConflict) Decision {
	a.asked = append(a.asked, c)
	if a.before != nil {
		a.before(c)
	}
	if len(a.answers) == 0 {
		return Undecided
	}
	answer := a.answers[0]
	a.answers = a.answers[1:]
	return answer
}

func askOptions(t *testing.T, target Target, a *asker) Options {
	t.Helper()
	opts := skillOptions(t)
	opts.Targets = []Target{target}
	opts.Conflicts, opts.Ask = AskConflicts, a.ask
	return opts
}

func installOne(t *testing.T, opts Options) TargetResult {
	t.Helper()
	results, err := installTestBundle(t.Context(), opts)
	requireOK(t, err)
	if len(results) != 1 {
		t.Fatalf("results: %+v", results)
	}
	return results[0]
}

func TestReplaceBacksUpTheWholeSkillDirectory(t *testing.T) {
	a := &asker{answers: []Decision{Replace}}
	opts := askOptions(t, Claude, a)
	root := opts.Overrides[Claude].SkillsDir
	dir := filepath.Join(root, "shipit-qa")
	manifest, err := Manifest()
	requireOK(t, err)
	// An edited managed skill keeps a receipt that no longer matches.
	edited := fmt.Appendf([]byte("---\nname: shipit-qa\ndescription: mine\n---\nMy QA.\n"), "%s%d %s%s", receiptPrefix, manifest.Version, strings.Repeat("0", 64), receiptSuffix)
	writeFile(t, filepath.Join(dir, skillFile), edited, 0640)
	writeFile(t, filepath.Join(dir, "scripts", "run.sh"), []byte("#!/bin/sh\n"), 0750)
	requireOK(t, os.Symlink("/outside/of/the/root", filepath.Join(dir, "outside")))

	result := installOne(t, opts)
	got := bySkill(result)["shipit-qa"]
	if result.Status != Complete || got.Status != Replaced || len(got.Replaced) != 1 || len(a.asked) != 1 {
		t.Fatalf("replace: %+v asked %+v", result, a.asked)
	}
	asked := a.asked[0]
	if asked.Target != Claude || asked.Skill != "shipit-qa" || asked.Path != dir || asked.Reason != ReasonEdited ||
		asked.Destination != filepath.Join(dir, skillFile) {
		t.Fatalf("question: %+v", asked)
	}
	replaced := got.Replaced[0]
	if replaced.Path != dir || replaced.Reason != ReasonEdited || filepath.Dir(replaced.BackupPath) != opts.BackupDir ||
		!strings.HasPrefix(filepath.Base(replaced.BackupPath), "claude-shipit-qa-") {
		t.Fatalf("replacement: %+v", replaced)
	}
	// The backup holds the bytes and modes of every entry, and the link
	// itself rather than what it names.
	if !bytes.Equal(readFile(t, filepath.Join(replaced.BackupPath, skillFile)), edited) ||
		string(readFile(t, filepath.Join(replaced.BackupPath, "scripts", "run.sh"))) != "#!/bin/sh\n" {
		t.Fatal("backup bytes differ")
	}
	for path, mode := range map[string]fs.FileMode{skillFile: 0640, "scripts/run.sh": 0750} {
		info, err := os.Stat(filepath.Join(replaced.BackupPath, path))
		requireOK(t, err)
		if info.Mode().Perm() != mode {
			t.Fatalf("%s mode %v", path, info.Mode())
		}
	}
	if link, err := os.Readlink(filepath.Join(replaced.BackupPath, "outside")); err != nil || link != "/outside/of/the/root" {
		t.Fatalf("link backup: %q %v", link, err)
	}
	if !PersonalSkillCurrent(Claude, "shipit-qa", root) {
		t.Fatal("replacement did not install the bundled version")
	}
	assertAbsent(t, filepath.Join(dir, "scripts"))
	entries, err := os.ReadDir(root)
	requireOK(t, err)
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".") {
			t.Fatalf("residue %s", entry.Name())
		}
	}
}

func TestKeepCountsAsSynchronizedAndIsRemembered(t *testing.T) {
	a := &asker{answers: []Decision{Keep}}
	opts := askOptions(t, Claude, a)
	root := opts.Overrides[Claude].SkillsDir
	path := filepath.Join(root, "shipit-shape", skillFile)
	writeFile(t, path, []byte("---\nname: shipit-shape\ndescription: mine\n---\nMy shaping.\n"), 0600)

	result := installOne(t, opts)
	got := bySkill(result)["shipit-shape"]
	if result.Status != Complete || got.Status != Kept || got.KeptPath != filepath.Dir(path) || got.Reason != ReasonUnmanaged ||
		got.ConflictPath != "" || got.Error != "" || len(a.asked) != 1 {
		t.Fatalf("keep: %+v", result)
	}
	if !strings.Contains(string(readFile(t, path)), "My shaping.") || PersonalSkillCurrent(Claude, "shipit-shape", root) {
		t.Fatal("kept skill changed or counted as the bundled version")
	}

	// The same bytes are kept without asking, even when nobody can answer.
	opts.Conflicts, opts.Ask = ReportConflicts, nil
	again := installOne(t, opts)
	if got := bySkill(again)["shipit-shape"]; again.Status != Complete || got.Status != Kept || got.KeptPath != filepath.Dir(path) {
		t.Fatalf("remembered keep: %+v", again)
	}

	// An edit asks again.
	writeFile(t, path, []byte("---\nname: shipit-shape\ndescription: mine\n---\nMy shaping, revised.\n"), 0600)
	edited := installOne(t, opts)
	if got := bySkill(edited)["shipit-shape"]; edited.Status != Incomplete || got.Status != Conflict || got.Reason != ReasonUnmanaged {
		t.Fatalf("edited keep: %+v", edited)
	}
	opts.Conflicts, opts.Ask = AskConflicts, a.ask
	a.answers = []Decision{Keep}
	if result := installOne(t, opts); result.Status != Complete || len(a.asked) != 2 {
		t.Fatalf("re-asked keep: %+v", result)
	}

	// A new bundle version asks again.
	bundled := fixtureBundle(t, 1, map[string]string{"shipit-shape": "one"}, nil)
	for _, policy := range []Policy{KeepConflicts, ReportConflicts} {
		opts.Conflicts, opts.Ask = policy, nil
		results, err := install(t.Context(), opts, bundled, defaults())
		requireOK(t, err)
		if results[0].Status != Complete {
			t.Fatalf("version one: %+v", results)
		}
	}
	next := fixtureBundle(t, 2, map[string]string{"shipit-shape": "two"}, []BundleVersion{bundled.manifest.BundleVersion})
	results, err := install(t.Context(), opts, next, defaults())
	requireOK(t, err)
	if got := results[0].Skills[0]; got.Status != Conflict {
		t.Fatalf("bundle version change kept without asking: %+v", got)
	}
}

func TestReplacingUnrecognizedAndLegacyEntries(t *testing.T) {
	a := &asker{answers: []Decision{Replace, Replace}}
	opts := askOptions(t, Codex, a)
	codex := opts.Overrides[Codex]
	// A legacy duplicate and an unrecognized destination for the same skill.
	legacy := filepath.Join(codex.LegacyDir, "shipit-shape")
	writeFile(t, filepath.Join(legacy, skillFile), []byte("legacy shaping"), 0600)
	unrecognized := filepath.Join(codex.SkillsDir, "shipit-shape")
	writeFile(t, filepath.Join(unrecognized, "notes.txt"), []byte("notes"), 0600)

	result := installOne(t, opts)
	got := bySkill(result)["shipit-shape"]
	if result.Status != Complete || got.Status != Replaced || len(got.Replaced) != 2 ||
		got.Replaced[0].Path != legacy || got.Replaced[0].Reason != ReasonDuplicate ||
		got.Replaced[1].Path != unrecognized || got.Replaced[1].Reason != ReasonUnrecognized {
		t.Fatalf("replacements: %+v", got)
	}
	assertAbsent(t, legacy)
	if string(readFile(t, filepath.Join(got.Replaced[0].BackupPath, skillFile))) != "legacy shaping" ||
		string(readFile(t, filepath.Join(got.Replaced[1].BackupPath, "notes.txt"))) != "notes" ||
		!PersonalSkillCurrent(Codex, "shipit-shape", codex.SkillsDir) {
		t.Fatalf("legacy and unrecognized backups: %+v", got)
	}
}

func TestReplacementRefusesChangedOrUnverifiableEntries(t *testing.T) {
	t.Run("changed after the question", func(t *testing.T) {
		a := &asker{answers: []Decision{Replace}}
		opts := askOptions(t, Codex, a)
		path := filepath.Join(opts.Overrides[Codex].SkillsDir, "shipit-qa", skillFile)
		writeFile(t, path, []byte("mine"), 0600)
		a.before = func(SkillConflict) { writeFile(t, path, []byte("mine, edited while asked"), 0600) }
		got := bySkill(installOne(t, opts))["shipit-qa"]
		if got.Status != Conflict || !strings.Contains(got.Error, errChanged.Error()) ||
			string(readFile(t, path)) != "mine, edited while asked" {
			t.Fatalf("changed entry: %+v", got)
		}
		assertAbsent(t, opts.BackupDir)
	})
	t.Run("backup fails", func(t *testing.T) {
		for _, kind := range []string{"directory", "command", "link"} {
			a := &asker{answers: []Decision{Replace}}
			opts := askOptions(t, Claude, a)
			claude := opts.Overrides[Claude]
			path := filepath.Join(claude.SkillsDir, "shipit-qa")
			switch kind {
			case "directory":
				writeFile(t, filepath.Join(path, skillFile), []byte("mine"), 0600)
			case "command":
				path = filepath.Join(claude.LegacyDir, "shipit-qa.md")
				writeFile(t, path, []byte("my command"), 0600)
			case "link":
				requireOK(t, os.MkdirAll(claude.SkillsDir, 0700))
				requireOK(t, os.Symlink(t.TempDir(), path))
			}
			requireOK(t, os.MkdirAll(opts.BackupDir, 0700))
			requireOK(t, os.Chmod(opts.BackupDir, 0500))
			got := bySkill(installOne(t, opts))["shipit-qa"]
			requireOK(t, os.Chmod(opts.BackupDir, 0700))
			if got.Status != Failed || len(got.Replaced) != 0 {
				t.Fatalf("%s backup failure: %+v", kind, got)
			}
			if _, err := os.Lstat(path); err != nil {
				t.Fatalf("%s entry removed without a backup: %v", kind, err)
			}
			if entries, err := os.ReadDir(opts.BackupDir); err != nil || len(entries) != 0 {
				t.Fatalf("%s partial backup: %v %v", kind, entries, err)
			}
		}
	})
	t.Run("unreadable", func(t *testing.T) {
		a := &asker{answers: []Decision{Replace}}
		opts := askOptions(t, Codex, a)
		dir := filepath.Join(opts.Overrides[Codex].SkillsDir, "shipit-qa")
		writeFile(t, filepath.Join(dir, skillFile), []byte("mine"), 0600)
		requireOK(t, unix.Mkfifo(filepath.Join(dir, "pipe"), 0600))
		got := bySkill(installOne(t, opts))["shipit-qa"]
		if got.Status != Conflict || !strings.Contains(got.Error, "not a file, directory or link") {
			t.Fatalf("unverifiable entry: %+v", got)
		}
		// Keeping does not need a fingerprint, but it cannot be remembered.
		a.answers = []Decision{Keep}
		got = bySkill(installOne(t, opts))["shipit-qa"]
		if got.Status != Kept || !strings.Contains(got.Error, "not recorded") {
			t.Fatalf("unremembered keep: %+v", got)
		}
		assertAbsent(t, filepath.Join(opts.BackupDir, keptFile))
	})
	t.Run("reappears", func(t *testing.T) {
		a := &asker{answers: []Decision{Replace, Replace}}
		opts := askOptions(t, Codex, a)
		codex := opts.Overrides[Codex]
		legacy := filepath.Join(codex.LegacyDir, "shipit-qa", skillFile)
		writeFile(t, legacy, []byte("legacy"), 0600)
		writeFile(t, filepath.Join(codex.SkillsDir, "shipit-qa", skillFile), []byte("mine"), 0600)
		a.before = func(c SkillConflict) {
			if len(a.asked) == 2 {
				writeFile(t, legacy, []byte("legacy again"), 0600)
			}
		}
		got := bySkill(installOne(t, opts))["shipit-qa"]
		if got.Status != Conflict || len(got.Replaced) != 2 || !strings.Contains(got.Error, "reappeared") ||
			string(readFile(t, legacy)) != "legacy again" {
			t.Fatalf("reappearing entry: %+v", got)
		}
	})
}

func TestConflictPolicies(t *testing.T) {
	setup := func(t *testing.T, policy Policy) (Options, string) {
		opts := skillOptions(t)
		opts.Targets, opts.Conflicts = []Target{Codex}, policy
		path := filepath.Join(opts.Overrides[Codex].SkillsDir, "shipit-tad", skillFile)
		writeFile(t, path, []byte("mine"), 0600)
		return opts, path
	}
	opts, path := setup(t, ReportConflicts)
	if result := installOne(t, opts); result.Status != Incomplete || bySkill(result)["shipit-tad"].Reason != ReasonUnmanaged {
		t.Fatalf("report: %+v", result)
	}
	// Asking without a way to ask reports the conflict.
	opts.Conflicts = AskConflicts
	if result := installOne(t, opts); result.Status != Incomplete {
		t.Fatalf("ask without asker: %+v", result)
	}
	opts.Conflicts = KeepConflicts
	if got := bySkill(installOne(t, opts))["shipit-tad"]; got.Status != Kept || string(readFile(t, path)) != "mine" {
		t.Fatalf("keep all: %+v", got)
	}
	// Replacing all overrides a remembered keep.
	opts.Conflicts = ReplaceConflicts
	if got := bySkill(installOne(t, opts))["shipit-tad"]; got.Status != Replaced || len(got.Replaced) != 1 {
		t.Fatalf("replace all: %+v", got)
	}
}

func TestLinkedDestinationIsReplacedWithoutFollowing(t *testing.T) {
	opts := skillOptions(t)
	opts.Targets, opts.Conflicts = []Target{Claude}, ReplaceConflicts
	outside := t.TempDir()
	writeFile(t, filepath.Join(outside, skillFile), []byte("---\nname: shipit-qa\ndescription: outside\n---\nOutside.\n"), 0600)
	link := filepath.Join(opts.Overrides[Claude].SkillsDir, "shipit-qa")
	requireOK(t, os.MkdirAll(filepath.Dir(link), 0700))
	requireOK(t, os.Symlink(outside, link))

	got := bySkill(installOne(t, opts))["shipit-qa"]
	if got.Status != Replaced || got.Replaced[0].Reason != ReasonUnrecognized {
		t.Fatalf("linked destination: %+v", got)
	}
	if target, err := os.Readlink(got.Replaced[0].BackupPath); err != nil || target != outside {
		t.Fatalf("link backup: %q %v", target, err)
	}
	if !strings.Contains(string(readFile(t, filepath.Join(outside, skillFile))), "Outside.") {
		t.Fatal("followed the link out of the root")
	}
	if info, err := os.Lstat(link); err != nil || !info.IsDir() {
		t.Fatalf("destination: %v %v", info, err)
	}
}

func TestTreeHelpersFailClosed(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	requireOK(t, err)
	parent, err := openDirectory(dir, false)
	requireOK(t, err)
	defer parent.Close()
	fd := int(parent.Fd())
	if _, err := fingerprintAt(fd, "absent"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("absent fingerprint: %v", err)
	}

	// Entry and byte budgets bound every walk.
	many := filepath.Join(dir, "many")
	requireOK(t, os.Mkdir(many, 0700))
	for i := range maxTreeEntries {
		writeFile(t, filepath.Join(many, fmt.Sprint(i)), nil, 0600)
	}
	if _, err := fingerprintAt(fd, "many"); !errors.Is(err, errUnsafe) {
		t.Fatalf("entry budget: %v", err)
	}
	large, err := os.Create(filepath.Join(dir, "large"))
	requireOK(t, err)
	requireOK(t, large.Truncate(maxTreeBytes+1))
	requireOK(t, large.Close())
	if _, err := fingerprintAt(fd, "large"); !errors.Is(err, errUnsafe) {
		t.Fatalf("byte budget: %v", err)
	}

	// Unreadable files and directories cannot be fingerprinted or removed.
	writeFile(t, filepath.Join(dir, "locked", "file"), []byte("x"), 0000)
	if _, err := fingerprintAt(fd, "locked"); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("unreadable file: %v", err)
	}
	requireOK(t, os.Chmod(filepath.Join(dir, "locked"), 0000))
	if _, err := fingerprintAt(fd, "locked"); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("unreadable directory: %v", err)
	}
	if err := removeTree(fd, "locked"); err == nil {
		t.Fatal("removed an unreadable directory")
	}
	requireOK(t, os.Chmod(filepath.Join(dir, "locked"), 0700))
	requireOK(t, removeTree(fd, "locked"))
	requireOK(t, removeTree(fd, "locked"))

	// A name that reappeared keeps the set-aside entry where it is.
	writeFile(t, filepath.Join(dir, "name"), []byte("new"), 0600)
	writeFile(t, filepath.Join(dir, ".hidden"), []byte("old"), 0600)
	if err := restoreEntry(fd, dir, ".hidden", "name"); !errors.Is(err, errChanged) ||
		string(readFile(t, filepath.Join(dir, ".hidden"))) != "old" || string(readFile(t, filepath.Join(dir, "name"))) != "new" {
		t.Fatalf("restore over a new entry: %v", err)
	}
	if _, err := replaceEntry(t.Context(), dir, SkillConflict{Path: filepath.Join(dir, "absent", "entry")}, "print"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("replace below an absent directory: %v", err)
	}
	if _, err := replaceEntry(t.Context(), dir, SkillConflict{Path: filepath.Join(dir, "absent")}, "print"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("replace an absent entry: %v", err)
	}
}

func TestKeptRecordFailures(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	requireOK(t, err)
	dir := filepath.Join(base, "backups")
	choice := keptChoice{Target: Codex, Skill: "shipit-qa", Path: "/p", BundleVersion: 1, SHA256: "a"}
	if loadKept(dir) != nil {
		t.Fatal("absent record")
	}
	requireOK(t, recordKeep(dir, choice))
	other := choice
	other.Skill, other.BundleVersion = "shipit-tad", 2
	requireOK(t, recordKeep(dir, other))
	if kept := loadKept(dir); len(kept) != 1 || kept[0] != other {
		t.Fatalf("a newer bundle version drops older choices: %+v", kept)
	}
	writeFile(t, filepath.Join(dir, keptFile), []byte("not json"), 0600)
	if loadKept(dir) != nil {
		t.Fatal("corrupt record")
	}
	requireOK(t, os.Remove(filepath.Join(dir, keptFile)))
	requireOK(t, os.Mkdir(filepath.Join(dir, keptFile), 0700))
	if err := recordKeep(dir, choice); err == nil {
		t.Fatal("replaced a directory record")
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 1 {
		t.Fatalf("staging residue: %v", entries)
	}
	requireOK(t, os.Chmod(dir, 0500))
	defer os.Chmod(dir, 0700)
	if err := recordKeep(dir, choice); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("read-only record directory: %v", err)
	}
	if err := recordKeep(filepath.Join(dir, "nested"), choice); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("uncreatable record directory: %v", err)
	}
}

func TestReplacementFailuresAfterTheBackup(t *testing.T) {
	t.Run("removal fails", func(t *testing.T) {
		opts := skillOptions(t)
		opts.Targets, opts.Conflicts = []Target{Claude}, ReplaceConflicts
		dir := filepath.Join(opts.Overrides[Claude].SkillsDir, "shipit-qa")
		writeFile(t, filepath.Join(dir, skillFile), []byte("mine"), 0600)
		writeFile(t, filepath.Join(dir, "fixed", "file"), []byte("fixed"), 0600)
		requireOK(t, os.Chmod(filepath.Join(dir, "fixed"), 0500))
		t.Cleanup(func() {
			for _, root := range []string{opts.Overrides[Claude].SkillsDir, opts.BackupDir} {
				_ = filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
					if err == nil && entry.IsDir() {
						err = os.Chmod(path, 0700)
					}
					return err
				})
			}
		})
		got := bySkill(installOne(t, opts))["shipit-qa"]
		if got.Status != Failed || len(got.Replaced) != 1 || !strings.Contains(got.Error, "could not remove") ||
			string(readFile(t, filepath.Join(got.Replaced[0].BackupPath, "fixed", "file"))) != "fixed" {
			t.Fatalf("removal failure: %+v", got)
		}
		assertAbsent(t, dir)
	})
	t.Run("rescan fails", func(t *testing.T) {
		a := &asker{answers: []Decision{Replace}}
		opts := askOptions(t, Codex, a)
		codex := opts.Overrides[Codex]
		writeFile(t, filepath.Join(codex.SkillsDir, "shipit-delegate", skillFile), []byte("mine"), 0600)
		blocked := filepath.Join(codex.LegacyDir, "blocked")
		requireOK(t, os.MkdirAll(codex.LegacyDir, 0700))
		a.before = func(SkillConflict) { requireOK(t, os.Mkdir(blocked, 0000)) }
		result := installOne(t, opts)
		requireOK(t, os.Chmod(blocked, 0700))
		got := bySkill(result)
		if got["shipit-delegate"].Status != Failed || len(got["shipit-delegate"].Replaced) != 1 ||
			got["shipit-tad"].Status != Failed || result.Status != Incomplete {
			t.Fatalf("rescan failure: %+v", result)
		}
		assertAbsent(t, filepath.Join(codex.SkillsDir, "shipit-tad"))
	})
	t.Run("helpers", func(t *testing.T) {
		dir, err := filepath.EvalSymlinks(t.TempDir())
		requireOK(t, err)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if _, err := replaceEntry(ctx, dir, SkillConflict{Path: filepath.Join(dir, "x")}, "sum"); !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled replacement: %v", err)
		}
		parent, err := openDirectory(dir, false)
		requireOK(t, err)
		defer parent.Close()
		writeFile(t, filepath.Join(dir, "copy"), []byte("copy"), 0600)
		if err := verifyCopy(int(parent.Fd()), "copy", "other"); err == nil {
			t.Fatal("verified a different copy")
		}
		// An entry below a directory others can write is not trusted.
		shared := filepath.Join(dir, "shared")
		writeFile(t, filepath.Join(shared, "entry"), []byte("x"), 0600)
		requireOK(t, os.Chmod(shared, 0770))
		if _, err := fingerprintPath(filepath.Join(shared, "entry")); !errors.Is(err, errUnsafe) {
			t.Fatalf("untrusted parent: %v", err)
		}
		// A backup directory that cannot be created leaves nothing behind.
		if _, err := backupEntry(filepath.Join(dir, "copy", "backups"), SkillConflict{}, int(parent.Fd()), "copy", "sum"); err == nil {
			t.Fatal("backed up below a file")
		}
	})
}
