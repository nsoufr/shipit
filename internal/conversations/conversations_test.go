package conversations

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

const (
	task  = "0123456789abcdef0123456789abcdef"
	other = "fedcba9876543210fedcba9876543210"
	idA   = "11111111-1111-4111-8111-111111111111"
	idB   = "22222222-2222-4222-8222-222222222222"
	idC   = "33333333-3333-4333-8333-333333333333"
)

func ok(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func jsonLine(t *testing.T, v any) string {
	t.Helper()
	data, err := json.Marshal(v)
	ok(t, err)
	return string(data) + "\n"
}

func write(t *testing.T, path, content string, mod time.Time) {
	t.Helper()
	ok(t, os.MkdirAll(filepath.Dir(path), 0o700))
	ok(t, os.WriteFile(path, []byte(content), 0o600))
	ok(t, os.Chtimes(path, mod, mod))
}

func claudeUser(t *testing.T, dir string, content any, extra map[string]any) string {
	line := map[string]any{"type": "user", "cwd": dir, "sessionId": "ignored", "timestamp": "2026-12-01T10:00:00.000Z",
		"message": map[string]any{"role": "user", "content": content}}
	for k, v := range extra {
		line[k] = v
	}
	return jsonLine(t, line)
}

func claudeFile(t *testing.T, root, dir, id string, mod time.Time, body string) string {
	t.Helper()
	path := filepath.Join(root, "projects", claudeSlug(dir), id+".jsonl")
	write(t, path, body, mod)
	return path
}

func TestClaudeFindsTheTaskConversationsOfTheProjectWorktrees(t *testing.T) {
	root, work, elsewhere := t.TempDir(), "/work/repo", "/work/other"
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	brief := "Shipit task " + task + " in project p (shaping, revision 2): Fix login"
	// A dispatched slash command, after a snapshot line and a meta caveat.
	claudeFile(t, root, work, idA, now.Add(-time.Hour), jsonLine(t, map[string]any{"type": "file-history-snapshot"})+
		"not json\n"+
		claudeUser(t, work, "Caveat: local commands", map[string]any{"isMeta": true})+
		claudeUser(t, work, "<command-message>shipit-shape is running…</command-message>\n<command-name>/shipit-shape</command-name>\n<command-args>"+brief+"</command-args>", nil))
	// A custom prompt in text blocks, after a tool result.
	claudeFile(t, root, work, idB, now, jsonLine(t, map[string]any{"type": "user", "cwd": work, "timestamp": "bad"})+
		claudeUser(t, work, []any{map[string]any{"type": "tool_result", "content": "x"}}, nil)+
		claudeUser(t, work, []any{map[string]any{"type": "text", "text": "\n\x1b[31m" + brief + "‮\n\nWhy?"}}, nil))
	// Another task, a longer task ID, another directory, a sidechain and a
	// name that is no session ID are not the task's.
	claudeFile(t, root, work, idC, now, claudeUser(t, work, "Shipit task "+other+" in project p", nil))
	claudeFile(t, root, work, "44444444-4444-4444-8444-444444444444", now, claudeUser(t, work, "Shipit task "+task+"0 in project p", nil))
	claudeFile(t, root, elsewhere, "55555555-5555-4555-8555-555555555555", now, claudeUser(t, elsewhere, brief, nil))
	claudeFile(t, root, work, "66666666-6666-4666-8666-666666666666", now, claudeUser(t, work, brief, map[string]any{"isSidechain": true}))
	claudeFile(t, root, work, "notes", now, claudeUser(t, work, brief, nil))
	// A transcript in the worktree's directory that records another cwd.
	claudeFile(t, root, work, "77777777-7777-4777-8777-777777777777", now, claudeUser(t, "/work-repo", brief, nil))

	source := NewClaude(root)
	found, err := source.Find(t.Context(), Query{Task: task, Dirs: []string{work}})
	ok(t, err)
	if len(found) != 2 {
		t.Fatalf("found %+v", found)
	}
	newest, older := found[0], found[1]
	if newest.ID != idB || newest.Harness != "claude" || newest.Dir != work || !newest.Updated.Equal(now) || !newest.Started.Equal(time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)) ||
		newest.Summary != "[31m"+brief {
		t.Fatalf("newest %+v", newest)
	}
	if older.ID != idA || !older.Started.Equal(time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)) || older.Summary != "/shipit-shape "+brief {
		t.Fatalf("older %+v", older)
	}
	// An unchanged transcript is not read again; a changed one is.
	ok(t, os.Remove(filepath.Join(root, "projects", claudeSlug(work), idC+".jsonl")))
	path := filepath.Join(root, "projects", claudeSlug(work), idA+".jsonl")
	ok(t, os.Chmod(path, 0))
	again, err := source.Find(t.Context(), Query{Task: task, Dirs: []string{work}})
	ok(t, err)
	if len(again) != 2 || len(source.store.cache) != 5 {
		t.Fatalf("cached find %+v, %d cached", again, len(source.store.cache))
	}
	ok(t, os.Chmod(path, 0o600))
	write(t, path, claudeUser(t, work, "Unrelated", nil), now.Add(time.Minute))
	again, err = source.Find(t.Context(), Query{Task: task, Dirs: []string{work}})
	ok(t, err)
	if len(again) != 1 || again[0].ID != idB {
		t.Fatalf("changed transcript %+v", again)
	}
	// A canceled find reads nothing.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if found, err := source.Find(ctx, Query{Task: task, Dirs: []string{work}}); !errors.Is(err, ErrPartial) || len(found) != 0 {
		t.Fatalf("canceled find %+v %v", found, err)
	}
}

func TestClaudeReadsOnlyRegularFilesInsideTheStoreAndOnlyTheirHead(t *testing.T) {
	root, outside, work := t.TempDir(), t.TempDir(), "/work/repo"
	now := time.Now()
	brief := claudeUser(t, work, "Shipit task "+task+": x", nil)
	slug := filepath.Join(root, "projects", claudeSlug(work))
	// A transcript outside the store, reached through a file or directory
	// symlink, is never read.
	write(t, filepath.Join(outside, idA+".jsonl"), brief, now)
	ok(t, os.MkdirAll(slug, 0o700))
	ok(t, os.Symlink(filepath.Join(outside, idA+".jsonl"), filepath.Join(slug, idA+".jsonl")))
	ok(t, os.Symlink(outside, filepath.Join(root, "projects", claudeSlug("/work/linked"))))
	// A FIFO is skipped without blocking.
	ok(t, syscall.Mkfifo(filepath.Join(slug, idB+".jsonl"), 0o600))
	// The first user message beyond the head limit is not found.
	claudeFile(t, root, work, idC, now, jsonLine(t, map[string]any{"type": "summary", "summary": strings.Repeat("x", headLimit)})+brief)
	found, err := NewClaude(root).Find(t.Context(), Query{Task: task, Dirs: []string{work, "/work/linked"}})
	if err == nil || len(found) != 0 {
		t.Fatalf("head bound must report a partial read: %+v %v", found, err)
	}
	// A transcript of the store's own is found, to show the fixture works.
	claudeFile(t, root, work, "44444444-4444-4444-8444-444444444444", now, brief)
	if found, _ := NewClaude(root).Find(t.Context(), Query{Task: task, Dirs: []string{work}}); len(found) != 1 {
		t.Fatalf("found %+v", found)
	}
	// A head that does not open or is not a regular file says nothing.
	r, err := os.OpenRoot(root)
	ok(t, err)
	defer r.Close()
	for _, name := range []string{"missing.jsonl", filepath.Join("projects", claudeSlug(work), idB+".jsonl")} {
		if h := readHead(r, name, parseClaude); h != (header{}) {
			t.Fatalf("%s: %+v", name, h)
		}
	}
}

func TestClaudeOpensAtMostMaxFilesNewestFirst(t *testing.T) {
	root, work := t.TempDir(), "/work/repo"
	base := time.Now().Add(-time.Hour)
	for i := range maxFiles + 1 {
		id := fmt.Sprintf("%08x-0000-4000-8000-000000000000", i)
		claudeFile(t, root, work, id, base.Add(time.Duration(i)*time.Second), claudeUser(t, work, "Shipit task "+task, nil))
	}
	found, err := NewClaude(root).Find(t.Context(), Query{Task: task, Dirs: []string{work}})
	if err == nil {
		t.Fatal("file limit was not reported as a partial read")
	}
	if len(found) != maxFiles || found[0].ID != fmt.Sprintf("%08x-0000-4000-8000-000000000000", maxFiles) ||
		found[len(found)-1].ID != "00000001-0000-4000-8000-000000000000" {
		t.Fatalf("found %d, newest %s", len(found), found[0].ID)
	}
}

func codexFile(t *testing.T, root, day, name string, mod time.Time, lines ...any) {
	t.Helper()
	var body strings.Builder
	for _, line := range lines {
		body.WriteString(jsonLine(t, line))
	}
	write(t, filepath.Join(root, "sessions", day, name), body.String(), mod)
}

func meta(id, dir, at string) map[string]any {
	return map[string]any{"timestamp": "2026-12-02T09:00:00.000Z", "type": "session_meta",
		"payload": map[string]any{"id": id, "cwd": dir, "timestamp": at, "base_instructions": strings.Repeat("i", 4000)}}
}

func codexUser(text string) map[string]any {
	return map[string]any{"type": "response_item", "payload": map[string]any{"type": "message", "role": "user",
		"content": []any{map[string]any{"type": "input_text", "text": text}}}}
}

func TestCodexFindsTheTaskRolloutsOfTheProjectWorktrees(t *testing.T) {
	root, work := t.TempDir(), "/work/repo"
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	brief := "$shipit-investigate Shipit task " + task + " in project p (backlog, revision 1): Fix login"
	codexFile(t, root, "2026/12/02", "rollout-2026-12-02T09-00-00-"+idA+".jsonl", now.Add(-time.Hour),
		meta(idA, work, "2026-12-02T09:00:01.000Z"),
		codexUser("<environment_context>\n<cwd>"+work+"</cwd>"),
		codexUser("# AGENTS.md instructions for "+work),
		map[string]any{"type": "event_msg", "payload": map[string]any{"type": "user_message", "message": brief}})
	// The person's message as a response item, with the line's timestamp.
	codexFile(t, root, "2026/12/09", "rollout-2026-12-09T09-00-00-"+idB+".jsonl", now,
		meta(idB, work, ""), map[string]any{"type": "turn_context", "payload": "x"}, codexUser(brief+"\nmore"))
	// Another task, another directory, and an ID that is not a UUID.
	codexFile(t, root, "2026/12/09", "rollout-2026-12-09T10-00-00-"+idC+".jsonl", now, meta(idC, work, ""), codexUser("Shipit task "+other))
	codexFile(t, root, "2026/12/09", "rollout-2026-12-09T11-00-00-x.jsonl", now, meta("x", work, ""), codexUser(brief))
	codexFile(t, root, "2026/12/08", "rollout-2026-12-08T11-00-00-y.jsonl", now, meta("44444444-4444-4444-8444-444444444444", "/elsewhere", ""), codexUser(brief))
	// Files outside the day directories, or not named as rollouts, are not read.
	codexFile(t, root, "2026/12", "rollout-misplaced.jsonl", now, meta("55555555-5555-4555-8555-555555555555", work, ""), codexUser(brief))
	codexFile(t, root, "2026/12/08", "notes.jsonl", now, meta("66666666-6666-4666-8666-666666666666", work, ""), codexUser(brief))

	found, err := NewCodex(root).Find(t.Context(), Query{Task: task, Dirs: []string{work}})
	ok(t, err)
	if len(found) != 2 || found[0].ID != idB || found[0].Harness != "codex" || found[0].Summary != brief ||
		!found[0].Started.Equal(time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)) {
		t.Fatalf("found %+v", found)
	}
	if found[1].ID != idA || !found[1].Started.Equal(time.Date(2026, 12, 2, 9, 0, 1, 0, time.UTC)) || found[1].Summary != brief {
		t.Fatalf("older %+v", found[1])
	}
}

func TestCodexOpensAtMostMaxFilesNewestFirst(t *testing.T) {
	root, work := t.TempDir(), "/work/repo"
	now := time.Now()
	for i := range maxFiles + 1 {
		day := fmt.Sprintf("2026/%02d/%02d", 1+i/28%12, 1+i%28)
		id := fmt.Sprintf("%08x-0000-4000-8000-000000000000", i)
		codexFile(t, root, day, "rollout-"+id+".jsonl", now, meta(id, work, ""), codexUser("Shipit task "+task))
	}
	found, err := NewCodex(root).Find(t.Context(), Query{Task: task, Dirs: []string{work}})
	if err == nil {
		t.Fatal("file limit was not reported as a partial read")
	}
	if len(found) != maxFiles {
		t.Fatalf("found %d", len(found))
	}
	for _, c := range found {
		if c.ID == "00000000-0000-4000-8000-000000000000" {
			t.Fatal("the oldest rollout was read")
		}
	}
}

type failing struct{ err error }

func (f failing) Find(context.Context, Query) ([]Conversation, error) { return nil, f.err }

type fixed []Conversation

func (f fixed) Find(context.Context, Query) ([]Conversation, error) { return f, nil }

func TestFindMergesSourcesNewestFirst(t *testing.T) {
	now := time.Now()
	found, err := Find(t.Context(), []Source{failing{errors.New("unreadable")}, fixed{{ID: idB, Updated: now}, {ID: idC, Updated: now.Add(time.Hour)}},
		fixed{{ID: idA, Updated: now}}}, Query{})
	if err != nil || len(found) != 3 || found[0].ID != idC || found[1].ID != idA || found[2].ID != idB {
		t.Fatalf("merged %+v %v", found, err)
	}
	if _, err := Find(t.Context(), []Source{failing{errors.New("a")}, failing{errors.New("b")}}, Query{}); err == nil {
		t.Fatal("every source failed without an error")
	}
	if found, err := Find(t.Context(), nil, Query{}); err != nil || found != nil {
		t.Fatalf("no sources %+v %v", found, err)
	}
	// A missing or relative store fails its source.
	for _, root := range []string{"", "relative", filepath.Join(t.TempDir(), "missing")} {
		if _, err := NewClaude(root).Find(t.Context(), Query{Task: task}); err == nil {
			t.Fatalf("claude store %q", root)
		}
		if _, err := NewCodex(root).Find(t.Context(), Query{Task: task}); err == nil {
			t.Fatalf("codex store %q", root)
		}
	}
}

func TestStoreRootPrefersTheShipitOverrideThenTheHarnessVariable(t *testing.T) {
	env := map[string]string{}
	getenv := func(k string) string { return env[k] }
	root := func() string { return StoreRoot(getenv, "SHIPIT_CLAUDE_CONFIG_DIR", "CLAUDE_CONFIG_DIR", ".claude") }
	if root() != "" {
		t.Fatal("no home")
	}
	env["HOME"] = "/home/p"
	if root() != "/home/p/.claude" {
		t.Fatal(root())
	}
	env["CLAUDE_CONFIG_DIR"] = "/cfg"
	if root() != "/cfg" {
		t.Fatal(root())
	}
	env["SHIPIT_CLAUDE_CONFIG_DIR"] = "/override"
	if root() != "/override" {
		t.Fatal(root())
	}
}

func TestSummariesAreOneSanitizedBoundedLine(t *testing.T) {
	for in, want := range map[string]string{
		"":                                "",
		"\n  \n":                          "",
		"a\tb\x07c​d\xff":                 "a b cd",
		"line two":                        "line two",
		strings.Repeat("é", 200):          strings.Repeat("é", summaryLimit-1) + "…",
		"<command-name>/x</command-name>": "/x",
	} {
		if got := summarize(in); got != want {
			t.Fatalf("summarize(%q) = %q, want %q", in, got, want)
		}
	}
	q := Query{Task: task}
	if (Query{}).matches("Shipit task "+task) || !q.matches("Shipit task "+task+"x and Shipit task "+task) ||
		q.matches("Shipit task "+task+"_") {
		t.Fatal("marker")
	}
	if messageText(json.RawMessage(`{"not":"text"}`), "text") != "" {
		t.Fatal("not a message")
	}
}

func TestTask60MainWorktreeDaemonPromptIsNotAConversation(t *testing.T) {
	root, work := t.TempDir(), "/work/repo"
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	run := "run_0123456789abcdef0123456789abcdef"
	brief := "Shipit task " + task + " in project p (phase build, revision 2, run " + run +
		").\nUse the executable in SHIPIT_BIN with task report and --run-id " + run + " to report the outcome."
	claudeFile(t, root, work, idA, now, claudeUser(t, work, "/shipit-build "+brief, nil))
	claudeFile(t, root, work, idB, now, claudeUser(t, work, "Shipit sent the shipit-build skill inline because the harness lacks its current version. Follow its instructions for the task below.\n\n# Skill\n\n"+brief, nil))
	claudeFile(t, root, work, idC, now, claudeUser(t, work, "Review this prior prompt:\n"+brief, nil))
	found, err := NewClaude(root).Find(t.Context(), Query{Task: task, Dirs: []string{work}})
	ok(t, err)
	if len(found) != 1 || found[0].ID != idC {
		t.Fatalf("shared main checkout included daemon prompts or excluded a manual conversation: %+v", found)
	}
}

type interruptingSource func() ([]Conversation, error)

func (f interruptingSource) Find(context.Context, Query) ([]Conversation, error) { return f() }

func TestTask60DiscoveryKeepsResultsFromInterruptedSources(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	source := interruptingSource(func() ([]Conversation, error) {
		cancel()
		return []Conversation{{ID: idA}}, ErrPartial
	})
	found, err := Find(ctx, []Source{source, interruptingSource(func() ([]Conversation, error) {
		t.Fatal("discovery opened another source after cancellation")
		return nil, nil
	})}, Query{Task: task})
	if !errors.Is(err, ErrPartial) || len(found) != 1 || found[0].ID != idA {
		t.Fatalf("interrupted discovery returned %+v, %v", found, err)
	}
	// A pre-canceled search never calls its sources.
	found, err = Find(ctx, []Source{source}, Query{Task: task})
	if !errors.Is(err, ErrPartial) || len(found) != 0 {
		t.Fatalf("pre-canceled discovery returned %+v, %v", found, err)
	}
}

func TestTask60SourceStopsBeforeOpeningHeadsWhenCanceled(t *testing.T) {
	root, work := t.TempDir(), "/work/repo"
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	claudeFile(t, root, work, idA, now, claudeUser(t, work, "Shipit task "+task, nil))
	codexFile(t, root, "2026/12/10", "rollout-a.jsonl", now, meta(idA, work, ""), codexUser("Shipit task "+task))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for _, s := range []Source{NewClaude(root), NewCodex(root)} {
		found, err := s.Find(ctx, Query{Task: task, Dirs: []string{work}})
		if !errors.Is(err, ErrPartial) || len(found) != 0 {
			t.Fatalf("canceled source returned %+v, %v", found, err)
		}
	}
}

func TestTask60SourceKeepsCompletedHeadAfterInterruption(t *testing.T) {
	root, work := t.TempDir(), "/work/repo"
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	name := claudeFile(t, root, work, idA, now, claudeUser(t, work, "Shipit task "+task, nil))
	info, err := os.Stat(name)
	ok(t, err)
	name, err = filepath.Rel(root, name)
	ok(t, err)
	s := newStore(root)
	r, err := s.open()
	ok(t, err)
	defer r.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	files := []file{{name, info}, {"another.jsonl", info}}
	found, err := s.read(ctx, r, "claude", files, Query{Task: task, Dirs: []string{work}}, func(name string, r io.Reader) header {
		defer cancel()
		return parseClaude(name, r)
	}, false)
	if !errors.Is(err, ErrPartial) || len(found) != 1 || found[0].ID != idA || len(s.cache) != 1 {
		t.Fatalf("partial results: %+v %v with %d cached heads", found, err, len(s.cache))
	}
}

func TestProjectSessionConversationsUseFirstUserMarkerAndRecordedDirectory(t *testing.T) {
	root, dir, outside := t.TempDir(), t.TempDir(), t.TempDir()
	at := time.Unix(1, 0)
	const id = "12345678-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	selected := strings.Repeat("a", 64)
	anotherProject := strings.Repeat("b", 64)
	marker := ProjectMarker(selected)
	for i, fixture := range []struct {
		first, second, recorded string
	}{
		{"/review " + marker, "", dir},
		{marker + ": inspect", "", dir},
		{marker + "-extra.", "", dir},
		{"x" + marker + ".", "", dir},
		{ProjectMarker(anotherProject) + ".", "", dir},
		{"Shipit task " + task + " in project selected", marker, dir},
		{marker, "", outside},
		{marker + "_elsewhere", "", dir},
		{marker + ". This session has no card.\n\nRead repo conventions.", "", dir},
		{"Shipit task " + task + " in project selected.\n\nQuote: " + marker + ".", "", dir},
		{marker + ".\n\nRead Shipit task " + task + ".", "", dir},
		{ProjectMarker(anotherProject) + ". See " + marker + " and Shipit task " + task + ".", "", dir},
		{"Shipit task " + strings.Repeat("c", 32) + ". See Shipit task " + task + " and " + marker + ".", "", dir},
		{"identifierShipit task " + task + ". See " + marker + ".", "", dir},
		{"identifier\x1b[31mShipit task " + task + "\x1b[0m. See " + marker + ".", "", dir},
	} {
		uuid := fmt.Sprintf("%08d%s", i, id[8:])
		claudeFile(t, root, dir, uuid, at, claudeUser(t, fixture.recorded, fixture.first, nil)+claudeUser(t, fixture.recorded, fixture.second, nil))
		codexFile(t, root, "2026/12/11", "rollout-"+uuid+".jsonl", at,
			meta(uuid, fixture.recorded, ""), codexUser(fixture.first), codexUser(fixture.second))
	}
	q := Query{Project: selected, Dirs: []string{dir}}
	for _, source := range []Source{NewClaude(root), NewCodex(root)} {
		got, err := source.Find(t.Context(), q)
		ids := make([]string, 0, len(got))
		for _, conversation := range got {
			ids = append(ids, conversation.ID)
		}
		slices.Sort(ids)
		if err != nil || !slices.Equal(ids, []string{"00000000" + id[8:], "00000001" + id[8:], "00000008" + id[8:], "00000010" + id[8:], "00000013" + id[8:], "00000014" + id[8:]}) {
			t.Fatalf("%T found %+v, %v", source, got, err)
		}
		q.Task = task
		if got, err := source.Find(t.Context(), q); err != nil || len(got) != 0 {
			t.Fatalf("%T accepted ambiguous query: %+v, %v", source, got, err)
		}
		q.Project = ""
		got, err = source.Find(t.Context(), q)
		ids = ids[:0]
		for _, conversation := range got {
			ids = append(ids, conversation.ID)
		}
		slices.Sort(ids)
		if err != nil || !slices.Equal(ids, []string{"00000005" + id[8:], "00000009" + id[8:]}) {
			t.Fatalf("%T card conversations: %+v, %v", source, got, err)
		}
		q.Task, q.Project = "", selected
	}
}
