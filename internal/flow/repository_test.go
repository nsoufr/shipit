package flow

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func put(t *testing.T, dir, name, data string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
}

const fixtureDefinition = `{"phases":[{"name":"triage","skills":{"inspect":"inspect/SKILL.md"},"worktree":"main","autopilot":{"skill":"inspect","harness":"codex","concurrency":2,"default":"on","script":"./source"}},{"name":"verify","watchers":[{"script":"./watch","args":["$task_id"],"interval":"5m","timeout":"1m","statuses":["queued","complete"]},{"script":"watch","interval":"10m"}]}],"done":"verify"}`

func TestRepositoryManifest(t *testing.T) {
	dir := t.TempDir()
	read := func() *Manifest {
		t.Helper()
		value, err := ReadRepository(dir)
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	if read() != nil {
		t.Fatal("absent flow appeared")
	}
	put(t, dir, RepositoryFile, fixtureDefinition)
	for _, file := range []string{"inspect/SKILL.md", "source", "watch"} {
		put(t, dir, file, file)
	}
	original := read()
	if !original.Valid() || len(original.Files) != 3 || original.ChangedPhases(read()) != nil {
		t.Fatalf("bad manifest: %+v", original)
	}
	if err := CheckFiles(dir, original.Definition); err != nil {
		t.Fatal(err)
	}
	if err := CheckFiles(filepath.Join(dir, "missing"), original.Definition); err == nil {
		t.Fatal("invalid config root accepted")
	}
	put(t, dir, RepositoryFile, strings.Replace(fixtureDefinition, `"worktree":"main"`, `"worktree":"isolated"`, 1))
	if got := original.ChangedPhases(read()); !slices.Equal(got, []string{"triage"}) {
		t.Fatal(got)
	}
	put(t, dir, RepositoryFile, fixtureDefinition)
	invalid := *original
	invalid.File = "bad"
	if invalid.Valid() {
		t.Fatal("accepted invalid flow bytes digest")
	}
	put(t, dir, "source", "edited")
	if got := original.ChangedPhases(read()); !slices.Equal(got, []string{"triage"}) {
		t.Fatal(got)
	}
	put(t, dir, "watch", "edited")
	if got := original.ChangedPhases(read()); !slices.Equal(got, original.Definition.Names()) {
		t.Fatal(got)
	}
	put(t, dir, RepositoryFile, fixtureDefinition+"\n")
	if got := original.ChangedPhases(read()); !slices.Equal(got, original.Definition.Names()) {
		t.Fatal(got)
	}
	tampered := *original
	tampered.Files = map[string]string{"wrong": hash([]byte("wrong"))}
	tampered.Digest = tampered.digest()
	if tampered.Valid() || ValidDigest(strings.ToUpper(original.Digest)) || ValidDigest("bad") {
		t.Fatal("bad digest accepted")
	}
}

func TestInvalidRepositoryFlows(t *testing.T) {
	valid := fixtureDefinition
	cases := map[string][2]string{
		"unknown nested field":     {`"harness":"codex"`, `"harness":"codex","unrecognized":true`},
		"duplicate JSON field":     {`"worktree":"main"`, `"worktree":"main","worktree":"isolated"`},
		"null":                     {`"worktree":"main"`, `"worktree":null`},
		"empty phases":             {valid, `{"phases":[],"done":"verify"}`},
		"duplicate phase":          {`"name":"triage"`, `"name":"verify"`},
		"reserved phase":           {`"name":"triage"`, `"name":"overview"`},
		"bad phase":                {`"name":"triage"`, `"name":"Triage"`},
		"unknown done phase":       {`"done":"verify"`, `"done":"missing"`},
		"bad worktree":             {`"worktree":"main"`, `"worktree":"random"`},
		"bad skill":                {`"inspect/SKILL.md"`, `"script.sh"`},
		"undeclared skill":         {`"skill":"inspect"`, `"skill":"unknown"`},
		"bad harness":              {`"harness":"codex"`, `"harness":"other"`},
		"bad concurrency":          {`"concurrency":2`, `"concurrency":0`},
		"bad default":              {`"default":"on"`, `"default":"yes"`},
		"bad source path":          {`"./source"`, `"../outside"`},
		"bad watcher timeout":      {`"timeout":"1m"`, `"timeout":"0s"`},
		"bad watcher interval":     {`"interval":"5m"`, `"interval":"three"`},
		"bad watcher argument":     {`"$task_id"`, `"x\u0000"`},
		"bad watcher status":       {`"queued","complete"`, `"queued","unknown"`},
		"duplicate watcher status": {`"queued","complete"`, `"queued","queued"`},
	}
	for name, pair := range cases {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			for _, file := range []string{"inspect/SKILL.md", "source", "watch"} {
				put(t, dir, file, file)
			}
			put(t, dir, RepositoryFile, strings.Replace(valid, pair[0], pair[1], 1))
			if _, err := ReadRepository(dir); err == nil {
				t.Fatal("accepted invalid flow")
			}
		})
	}
	p := Phase{Name: "triage", Watchers: make([]Watcher, 17)}
	if (Definition{Phases: []Phase{p}, Done: "triage"}).Validate() == nil {
		t.Fatal("oversized phase accepted")
	}
}

func TestRepositoryConfinement(t *testing.T) {
	parent := t.TempDir()
	dir := filepath.Join(parent, "repo")
	absent := filepath.Join(dir, "absent")
	if _, err := ReadRepository(absent); err == nil {
		t.Fatal("unavailable root accepted")
	}
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, RepositoryFile)
	if err := os.Symlink("missing", link); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadRepository(dir); err == nil {
		t.Fatal("dangling declaration treated as absent")
	}
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	put(t, dir, RepositoryFile, fixtureDefinition)
	put(t, dir, "inspect/SKILL.md", "skill")
	put(t, dir, "watch", "watch")
	put(t, parent, "source", "outside")
	path := filepath.Join(dir, "source")
	if err := os.Symlink("../source", path); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadRepository(dir); err == nil {
		t.Fatal("escape accepted")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mkfifo(path, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadRepository(dir); err == nil {
		t.Fatal("FIFO accepted")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	put(t, dir, "source", strings.Repeat("a", maxFile+1))
	if _, err := ReadRepository(dir); err == nil {
		t.Fatal("oversized file accepted")
	}
}

func TestCorrectionRepositoryCompanion(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "inspect"), 0700); err != nil {
		t.Fatal(err)
	}
	put(t, dir, RepositoryFile, fixtureDefinition)
	put(t, dir, "inspect/SKILL.md", "instructions")
	put(t, dir, "inspect/reference.txt", "first")
	put(t, dir, "source", "source")
	put(t, dir, "watch", "watch")
	first, err := ReadRepository(dir)
	if err != nil {
		t.Fatal(err)
	}
	put(t, dir, "inspect/reference.txt", "second")
	second, err := ReadRepository(dir)
	if err != nil {
		t.Fatal(err)
	}
	if first.Digest == second.Digest || !slices.Equal(first.ChangedPhases(second), []string{"triage"}) {
		t.Fatalf("companion edit did not invalidate triage: %v", first.ChangedPhases(second))
	}
}

func TestCorrectionRepositorySkillMustUseDedicatedDirectory(t *testing.T) {
	for _, flowInSkillDirectory := range []bool{false, true} {
		name := "checkout root"
		if flowInSkillDirectory {
			name = "directory containing flow file"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			skill, definition := "SKILL.md", RepositoryFile
			if flowInSkillDirectory {
				if err := os.Mkdir(filepath.Join(dir, "inspect"), 0700); err != nil {
					t.Fatal(err)
				}
				skill, definition = "inspect/SKILL.md", "inspect/flow.json"
				if err := os.Symlink(definition, filepath.Join(dir, RepositoryFile)); err != nil {
					t.Fatal(err)
				}
			}
			if flowInSkillDirectory {
				put(t, dir, skill, "Instructions")
			}
			put(t, dir, definition, `{"phases":[{"name":"triage","skills":{"inspect":"`+skill+`"}}],"done":"triage"}`)
			_, err := ReadRepository(dir)
			if err == nil || !strings.Contains(err.Error(), "dedicated skill directory") {
				t.Fatalf("expected a dedicated skill directory error, got %v", err)
			}
		})
	}
}

func TestCorrectionWatcherInterval(t *testing.T) {
	dir := t.TempDir()
	put(t, dir, RepositoryFile, strings.Replace(fixtureDefinition, "5m", "9s", 1))
	put(t, dir, "inspect/SKILL.md", "instructions")
	put(t, dir, "source", "source")
	put(t, dir, "watch", "watch")
	if _, err := ReadRepository(dir); err == nil {
		t.Fatal("accepted a watcher interval below ten seconds")
	}
}

func TestCorrectionRepositorySkillTreeBoundaries(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"skill", "skill/.git", "skill/nested"} {
		if err := os.Mkdir(filepath.Join(dir, name), 0700); err != nil {
			t.Fatal(err)
		}
	}
	put(t, dir, RepositoryFile, `{"phases":[{"name":"triage","skills":{"inspect":"skill/SKILL.md","other":"skill/SKILL.md"},"watchers":[{"script":"watch","interval":"10s"}]}],"done":"triage"}`)
	put(t, dir, "watch", "watch")
	put(t, dir, "skill/SKILL.md", "instructions")
	put(t, dir, "skill/.git/internal", "private metadata")
	put(t, dir, "skill/nested/evidence", "companion")
	good, err := ReadRepository(dir)
	if err != nil || !good.Valid() || len(good.SkillTrees) != 1 {
		t.Fatalf("unexpected skill tree: %v", err)
	}
	if err := good.CheckSkillTrees(dir, "skill/SKILL.md", "./skill/SKILL.md"); err != nil {
		t.Fatalf("one accepted skill tree should satisfy both references: %v", err)
	}
	if err := good.CheckSkillTrees(filepath.Join(dir, "missing"), "skill/SKILL.md"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unavailable isolated checkout: %v", err)
	}
	if err := good.CheckSkillTrees(dir, "SKILL.md"); err == nil {
		t.Fatal("isolated tree check hashed the checkout root")
	}
	put(t, dir, "skill/nested/.git", "additional Git metadata")
	if err := good.CheckSkillTrees(dir, "skill/SKILL.md"); err != nil {
		t.Fatalf("Git metadata changed the accepted digest: %v", err)
	}
	put(t, dir, "skill/nested/evidence", "changed companion")
	if err := good.CheckSkillTrees(dir, "skill/SKILL.md"); err == nil {
		t.Fatal("isolated tree check accepted a different companion")
	}
	put(t, dir, "skill/nested/evidence", "companion")

	for _, trees := range []map[string]string{
		{"other": good.SkillTrees["skill"]},
		{"skill": good.SkillTrees["skill"], "other": good.SkillTrees["skill"]},
	} {
		bad := *good
		bad.SkillTrees = trees
		bad.Digest = bad.digest()
		if bad.Valid() {
			t.Fatal("accepted a manifest with a deceptive skill tree map")
		}
	}

	mustMode := func(name string, mode os.FileMode) {
		t.Helper()
		if err := os.Chmod(filepath.Join(dir, name), mode); err != nil {
			t.Fatal(err)
		}
	}
	unavailable := func(name string) {
		t.Helper()
		mustMode(name, 0)
		defer mustMode(name, 0600)
		_, err := ReadRepository(dir)
		if !errors.Is(err, ErrObservationUnavailable) {
			t.Fatalf("%s: expected observation error, got %v", name, err)
		}
	}
	unavailable(RepositoryFile)
	unavailable("watch")
	unavailable("skill/nested/evidence")
	mustMode("skill/nested", 0)
	_, err = ReadRepository(dir)
	mustMode("skill/nested", 0700)
	if !errors.Is(err, ErrObservationUnavailable) {
		t.Fatalf("unreadable companion directory: %v", err)
	}

	companion := filepath.Join(dir, "skill", "linked")
	if err := os.Symlink("SKILL.md", companion); err != nil {
		t.Fatal(err)
	}
	changed, err := ReadRepository(dir)
	if err == nil || errors.Is(err, ErrObservationUnavailable) || !slices.Equal(good.ChangedPhases(changed), []string{"triage"}) {
		t.Fatalf("symlink must require renewed skill review: %v", err)
	}
}

func TestCorrectionFailedSkillReadsReturnFilesystemErrors(t *testing.T) {
	filename := filepath.Join(t.TempDir(), "fixture")
	file, err := os.OpenFile(filename, os.O_WRONLY|os.O_CREATE, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if _, _, err := readOpenedFile(file, maxFile); !errors.Is(err, unix.EBADF) {
		t.Fatalf("expected the read failure, got %v", err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := readOpenedFile(file, maxFile); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("expected the stat failure, got %v", err)
	}
}
