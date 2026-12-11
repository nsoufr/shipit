package flow

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func put(t *testing.T, dir, name, data string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
}

const fixtureDefinition = `{"phases":[{"name":"triage","skills":{"inspect":"SKILL.md"},"worktree":"main","autopilot":{"skill":"inspect","harness":"codex","concurrency":2,"default":"on","script":"./source"}},{"name":"verify","watchers":[{"script":"./watch","args":["$task_id"],"interval":"5m","timeout":"1m","statuses":["queued","complete"]},{"script":"watch","interval":"10m"}]}],"done":"verify"}`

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
	for _, file := range []string{"SKILL.md", "source", "watch"} {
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
		"bad skill":                {`"SKILL.md"`, `"script.sh"`},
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
			for _, file := range []string{"SKILL.md", "source", "watch"} {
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
	put(t, dir, "SKILL.md", "skill")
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
