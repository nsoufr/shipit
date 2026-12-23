package conversations

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/usage"
)

var usageNow = time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

func brief(id string) string {
	return "Shipit task " + id + " in project p (build, revision 1): Add tokens"
}

func claudeUsage(t *testing.T, id, model string, at time.Time, in, out, read int64) string {
	return jsonLine(t, map[string]any{"type": "assistant", "timestamp": at.Format(time.RFC3339Nano), "sessionId": "s",
		"message": map[string]any{"id": id, "model": model, "role": "assistant",
			"usage": map[string]any{"input_tokens": in, "cache_creation_input_tokens": 0, "cache_read_input_tokens": read, "output_tokens": out}}})
}

func codexMeta(t *testing.T, id, dir string) string {
	return jsonLine(t, map[string]any{"timestamp": "2026-12-10T10:00:00Z", "type": "session_meta", "payload": map[string]any{"id": id, "cwd": dir}})
}

func codexAsk(t *testing.T, text string) string {
	return jsonLine(t, map[string]any{"timestamp": "2026-12-10T10:00:01Z", "type": "event_msg", "payload": map[string]any{"type": "user_message", "message": text}})
}

func codexUsage(t *testing.T, response, model string, at time.Time, in, cached, out int64) string {
	return jsonLine(t, map[string]any{"timestamp": at.Format(time.RFC3339Nano), "type": "token_usage_record", "payload": map[string]any{
		"thread_id": "th", "response_id": response, "model": model,
		"usage": map[string]any{"input_tokens": in, "cached_input_tokens": cached, "output_tokens": out}}})
}

func codexLimits(t *testing.T, at time.Time, used float64, resets time.Time) string {
	return jsonLine(t, map[string]any{"timestamp": at.Format(time.RFC3339Nano), "type": "event_msg", "payload": map[string]any{
		"type": "token_count", "rate_limits": map[string]any{"limit_id": "codex",
			"primary": map[string]any{"used_percent": used, "window_minutes": 10080, "resets_at": resets.Unix()}}}})
}

func totals(records []usage.Record) map[string]int64 {
	out := map[string]int64{}
	for _, r := range records {
		out[r.ID] = r.Total()
	}
	return out
}

func usageOf(t *testing.T, source UsageSource, dirs ...string) UsageResult {
	t.Helper()
	result, err := source.Usage(t.Context(), UsageQuery{Dirs: dirs, From: usageNow.Add(-30 * 24 * time.Hour)})
	ok(t, err)
	return result
}

func TestClaudeUsageOfTheProjectsTaskSessions(t *testing.T) {
	root, work, elsewhere := t.TempDir(), "/work/repo", "/work/other"
	at := usageNow.Add(-time.Hour)
	session := claudeUser(t, work, brief(task), nil) +
		claudeUsage(t, "msg_1", "claude-opus-5-5", at, 10, 5, 100) +
		// The same message once per content block counts once.
		claudeUsage(t, "msg_1", "claude-opus-5-5", at, 10, 5, 100) +
		"not json\n" +
		strings.Repeat("x", usage.MaxLineBytes+1) + "\n" +
		claudeUsage(t, "msg_2", "claude-sonnet-5-5", at, 1, 1, 0)
	claudeFile(t, root, work, idA, usageNow, session)
	// A sub-agent transcript belongs to its session.
	write(t, filepath.Join(root, "projects", claudeSlug(work), idA, "subagents", "agent-a1.jsonl"),
		jsonLine(t, map[string]any{"type": "user", "isSidechain": true, "message": map[string]any{"role": "user", "content": "Explore"}})+
			claudeUsage(t, "msg_sub", "claude-haiku-5-5", at, 3, 3, 3), usageNow)
	write(t, filepath.Join(root, "projects", claudeSlug(work), idA, "subagents", "notes.txt"), "x", usageNow)
	// A session that names no task, another project's session and one
	// older than the window are not counted.
	claudeFile(t, root, work, idB, usageNow, claudeUser(t, work, "Just chatting", nil)+claudeUsage(t, "msg_b", "m", at, 7, 7, 7))
	write(t, filepath.Join(root, "projects", claudeSlug(work), idB, "subagents", "agent-b1.jsonl"), claudeUsage(t, "msg_bsub", "m", at, 7, 7, 7), usageNow)
	claudeFile(t, root, elsewhere, idC, usageNow, claudeUser(t, elsewhere, brief(task), nil)+claudeUsage(t, "msg_c", "m", at, 7, 7, 7))
	old := usageNow.Add(-40 * 24 * time.Hour)
	claudeFile(t, root, work, "44444444-4444-4444-8444-444444444444", old, claudeUser(t, work, brief(task), nil)+claudeUsage(t, "msg_old", "m", old, 7, 7, 7))
	// A longer ID is not a task ID.
	claudeFile(t, root, work, "55555555-5555-4555-8555-555555555555", usageNow, claudeUser(t, work, brief(task+"0"), nil)+claudeUsage(t, "msg_long", "m", at, 7, 7, 7))

	source := NewClaude(root)
	result := usageOf(t, source, work, work)
	got := totals(result.Records)
	want := map[string]int64{"msg_1": 115, "msg_2": 2, "msg_sub": 9}
	if len(got) != len(want) {
		t.Fatalf("records %v", got)
	}
	for id, total := range want {
		if got[id] != total {
			t.Fatalf("records %v", got)
		}
	}
	if result.Stats != (usage.Stats{Files: 2, Duplicates: 1, Malformed: 1, Oversized: 1}) || len(result.Observations) != 0 {
		t.Fatalf("stats %+v %v", result.Stats, result.Observations)
	}
}

// A growing file is read from the end of its last complete line; a file
// that shrank or was replaced is read again from the start.
func TestUsageFollowsGrowthTruncationAndRotation(t *testing.T) {
	root, work := t.TempDir(), "/work/repo"
	at := usageNow.Add(-time.Hour)
	head := claudeUser(t, work, brief(task), nil)
	first := claudeUsage(t, "msg_1", "m", at, 1, 1, 1)
	path := claudeFile(t, root, work, idA, usageNow.Add(-time.Minute), head+first+`{"type":"assistant"`)
	source := NewClaude(root)
	if got := totals(usageOf(t, source, work).Records); len(got) != 1 {
		t.Fatalf("an incomplete last line waits: %v", got)
	}
	// Completing the line and appending reads only the new bytes: the
	// already-read line is replaced by garbage of the same length.
	rest := `,"timestamp":"` + at.Format(time.RFC3339Nano) + `","message":{"id":"msg_2","usage":{"input_tokens":2,"output_tokens":2}}}` + "\n"
	write(t, path, head+strings.Repeat(" ", len(first)-1)+"\n"+`{"type":"assistant"`+rest+claudeUsage(t, "msg_3", "m", at, 3, 3, 3), usageNow)
	result := usageOf(t, source, work)
	if got := totals(result.Records); len(got) != 3 || got["msg_1"] != 3 || got["msg_2"] != 4 || got["msg_3"] != 9 || result.Stats.Malformed != 0 {
		t.Fatalf("appended %v %+v", got, result.Stats)
	}
	// Unchanged: nothing is read, even an unreadable file.
	ok(t, os.Chmod(path, 0))
	if got := totals(usageOf(t, source, work).Records); len(got) != 3 {
		t.Fatalf("cached %v", got)
	}
	ok(t, os.Chmod(path, 0o600))
	// Truncated: read again from the start.
	write(t, path, head+claudeUsage(t, "msg_4", "m", at, 4, 4, 4), usageNow.Add(time.Minute))
	if got := totals(usageOf(t, source, work).Records); len(got) != 1 || got["msg_4"] != 12 {
		t.Fatalf("truncated %v", got)
	}
	// Rotated: a new file replaces the path with more bytes.
	replacement := path + ".new"
	write(t, replacement, head+claudeUsage(t, "msg_5", "m", at, 5, 5, 5)+claudeUsage(t, "msg_6", "m", at, 6, 6, 6), usageNow.Add(2*time.Minute))
	ok(t, os.Rename(replacement, path))
	if got := totals(usageOf(t, source, work).Records); len(got) != 2 || got["msg_5"] != 15 || got["msg_6"] != 18 {
		t.Fatalf("rotated %v", got)
	}
	// Rewritten in place without growing: read again.
	write(t, path, head+claudeUsage(t, "msg_7", "m", at, 7, 7, 7)+claudeUsage(t, "msg_8", "m", at, 8, 8, 8), usageNow.Add(3*time.Minute))
	if got := totals(usageOf(t, source, work).Records); len(got) != 2 || got["msg_7"] != 21 {
		t.Fatalf("rewritten %v", got)
	}
	// A deleted file drops out.
	ok(t, os.Remove(path))
	if result := usageOf(t, source, work); len(result.Records) != 0 || len(source.store.usage) != 0 {
		t.Fatalf("deleted %+v", result)
	}
}

// A session that names its task only after it started is counted once it
// does, from its first line.
func TestUsageWaitsForTheTaskMarker(t *testing.T) {
	root, work := t.TempDir(), "/work/repo"
	at := usageNow.Add(-time.Hour)
	body := jsonLine(t, map[string]any{"type": "user", "cwd": work, "message": map[string]any{"role": "user", "content": []any{map[string]any{"type": "tool_result"}}}}) +
		claudeUsage(t, "msg_1", "m", at, 1, 1, 1)
	path := claudeFile(t, root, work, idA, usageNow.Add(-time.Minute), body)
	source := NewClaude(root)
	if result := usageOf(t, source, work); len(result.Records) != 0 || result.Stats.Files != 0 {
		t.Fatalf("unmarked %+v", result)
	}
	write(t, path, body+claudeUser(t, work, brief(task), nil)+claudeUsage(t, "msg_2", "m", at, 2, 2, 2), usageNow)
	if got := totals(usageOf(t, source, work).Records); len(got) != 2 {
		t.Fatalf("marked %v", got)
	}
}

func TestUsageFirstDispatchMarkerDeterminesAttribution(t *testing.T) {
	root, work := t.TempDir(), "/work/repo"
	at := usageNow.Add(-time.Hour)
	project := ProjectMarker(strings.Repeat("a", 64))
	card := brief(task)
	claudeFile(t, root, work, idA, usageNow, claudeUser(t, work, project+". See "+card, nil)+claudeUsage(t, "msg_1", "m", at, 1, 1, 1))
	claudeFile(t, root, work, idB, usageNow, claudeUser(t, work, card+". See "+project, nil)+claudeUsage(t, "msg_2", "m", at, 2, 2, 2))
	claudeFile(t, root, work, idC, usageNow, claudeUser(t, work, "identifier"+card+". See "+project, nil)+claudeUsage(t, "msg_3", "m", at, 3, 3, 3))
	write(t, filepath.Join(root, "sessions", "2026", "12", "10", "rollout-"+idA+".jsonl"), codexMeta(t, idA, work)+codexAsk(t, project+". See "+card)+codexUsage(t, "msg_1", "m", at, 100, 10, 10), usageNow)
	write(t, filepath.Join(root, "sessions", "2026", "12", "10", "rollout-"+idB+".jsonl"), codexMeta(t, idB, work)+codexAsk(t, card+". See "+project)+codexUsage(t, "msg_2", "m", at, 200, 20, 20), usageNow)
	write(t, filepath.Join(root, "sessions", "2026", "12", "10", "rollout-"+idC+".jsonl"), codexMeta(t, idC, work)+codexAsk(t, "identifier"+card+". See "+project)+codexUsage(t, "msg_3", "m", at, 300, 30, 30), usageNow)
	for _, source := range []UsageSource{NewClaude(root), NewCodex(root)} {
		result := usageOf(t, source, work)
		if len(result.Records) != 1 || result.Records[0].ID != "msg_2" {
			t.Fatalf("%T attributed records %+v, want only msg_2", source, result.Records)
		}
	}
}

func TestUsageIgnoresMalformedProjectMarker(t *testing.T) {
	root, work := t.TempDir(), "/work/repo"
	at := usageNow.Add(-time.Hour)
	first := ProjectMarker("next") + ". Then read " + brief(task)
	claudeFile(t, root, work, idA, usageNow, claudeUser(t, work, first, nil)+claudeUsage(t, "msg_1", "m", at, 1, 1, 1))
	write(t, filepath.Join(root, "sessions", "2026", "12", "10", "rollout-"+idA+".jsonl"), codexMeta(t, idA, work)+codexAsk(t, first)+codexUsage(t, "msg_1", "m", at, 100, 10, 10), usageNow)
	for _, source := range []UsageSource{NewClaude(root), NewCodex(root)} {
		result := usageOf(t, source, work)
		if len(result.Records) != 1 || result.Records[0].ID != "msg_1" {
			t.Fatalf("%T ignored task attribution after malformed project marker: %+v", source, result.Records)
		}
	}
}

func TestUsageBounds(t *testing.T) {
	root, work := t.TempDir(), "/work/repo"
	at := usageNow.Add(-time.Hour)
	claudeFile(t, root, work, idA, usageNow, claudeUser(t, work, brief(task), nil)+claudeUsage(t, "msg_1", "m", at, 1, 1, 1)+claudeUsage(t, "msg_2", "m", at, 2, 2, 2))
	claudeFile(t, root, work, idB, usageNow.Add(-time.Second), claudeUser(t, work, brief(task), nil)+strings.Repeat(" ", 4096)+"\n"+claudeUsage(t, "msg_3", "m", at, 3, 3, 3))
	// A symlink and a FIFO are never read.
	ok(t, os.Symlink(filepath.Join(root, "projects", claudeSlug(work), idA+".jsonl"), filepath.Join(root, "projects", claudeSlug(work), idC+".jsonl")))
	ok(t, syscall.Mkfifo(filepath.Join(root, "projects", claudeSlug(work), "66666666-6666-4666-8666-666666666666.jsonl"), 0o600))

	defer func(limit int64) { usageFileLimit = limit }(usageFileLimit)
	usageFileLimit = 4096
	result := usageOf(t, NewClaude(root), work)
	if got := totals(result.Records); len(got) != 2 || result.Stats.Skipped != 1 || result.Stats.Files != 1 {
		t.Fatalf("file limit %v %+v", got, result.Stats)
	}
	usageFileLimit = 1 << 30

	defer func(budget int64) { usageReadBudget = budget }(usageReadBudget)
	usageReadBudget = 10
	source := NewClaude(root)
	result = usageOf(t, source, work)
	if !result.Stats.Truncated || len(result.Records) > 1 {
		t.Fatalf("budget %+v", result)
	}
	// The next read continues where the budget stopped it.
	usageReadBudget = 1 << 30
	if result := usageOf(t, source, work); len(result.Records) != 3 || result.Stats.Truncated {
		t.Fatalf("continued %+v", result)
	}

	defer func(n int) { usageMaxFiles = n }(usageMaxFiles)
	usageMaxFiles = 1
	if result := usageOf(t, NewClaude(root), work); !result.Stats.Truncated || len(result.Records) != 2 {
		t.Fatalf("file count %+v", result)
	}
	usageMaxFiles = 2000

	// A canceled read reads nothing; a missing store is an error.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if result, err := NewClaude(root).Usage(ctx, UsageQuery{Dirs: []string{work}}); err != nil || len(result.Records) != 0 {
		t.Fatalf("canceled %+v %v", result, err)
	}
	if _, err := NewClaude("").Usage(t.Context(), UsageQuery{}); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing store: %v", err)
	}
}

func TestCodexUsageAndAccountQuota(t *testing.T) {
	root, work, elsewhere := t.TempDir(), "/work/repo", "/work/other"
	day := filepath.Join(root, "sessions", "2026", "12", "10")
	at := usageNow.Add(-time.Hour)
	week := usageNow.Add(53 * time.Hour)
	write(t, filepath.Join(day, "rollout-2026-12-10T10-00-00-"+idA+".jsonl"), codexMeta(t, idA, work)+codexAsk(t, "# AGENTS.md instructions")+codexAsk(t, brief(task))+
		jsonLine(t, map[string]any{"timestamp": "2026-12-10T10:00:02Z", "type": "turn_context", "payload": map[string]any{"model": "gpt-5-codex"}})+
		codexUsage(t, "resp_1", "", at, 100, 60, 9)+
		codexUsage(t, "resp_1", "", at, 100, 60, 9)+
		codexLimits(t, at, 70, week)+
		"{oops\n", usageNow.Add(-time.Minute))
	// Another directory's rollout is not the project's usage, but it is
	// the account's newest quota report.
	write(t, filepath.Join(day, "rollout-2026-12-10T11-00-00-"+idB+".jsonl"), codexMeta(t, idB, elsewhere)+codexAsk(t, brief(task))+
		codexUsage(t, "resp_2", "gpt-5", at, 5, 0, 5)+strings.Repeat(codexUsage(t, "resp_pad", "gpt-5", at, 1, 0, 1), 10)+
		codexLimits(t, usageNow.Add(-2*time.Minute), 86, week), usageNow)
	// A rollout without a session ID, a file of another name and an old
	// rollout are skipped.
	write(t, filepath.Join(day, "rollout-2026-12-10T09-00-00-x.jsonl"), codexMeta(t, "x", work)+codexAsk(t, brief(task))+codexUsage(t, "resp_x", "m", at, 5, 0, 5), usageNow)
	write(t, filepath.Join(day, "notes.jsonl"), codexMeta(t, idC, work), usageNow)
	old := usageNow.Add(-40 * 24 * time.Hour)
	write(t, filepath.Join(root, "sessions", "2026", "10", "01", "rollout-2026-10-01T10-00-00-"+idC+".jsonl"),
		codexMeta(t, idC, work)+codexAsk(t, brief(task))+codexUsage(t, "resp_old", "m", old, 5, 0, 5), old)

	defer func(n int64) { quotaTail = n }(quotaTail)
	quotaTail = int64(len(codexLimits(t, usageNow, 86, week)) + 10)
	source := NewCodex(root)
	result := usageOf(t, source, work)
	if len(result.Records) != 1 || result.Records[0] != (usage.Record{Harness: usage.Codex, Session: "th", ID: "resp_1", Model: "gpt-5-codex", At: at,
		Counts: usage.Counts{Input: 40, Output: 9, CacheRead: 60}}) {
		t.Fatalf("records %+v", result.Records)
	}
	if result.Stats != (usage.Stats{Files: 1, Duplicates: 1, Malformed: 1}) {
		t.Fatalf("stats %+v", result.Stats)
	}
	percents := []float64{}
	for _, o := range result.Observations {
		percents = append(percents, o.UsedPercent)
	}
	// The project's rollout reports 70 in full and in its tail.
	slices.Sort(percents)
	if !slices.Equal(percents, []float64{70, 70, 86}) {
		t.Fatalf("observations %+v", result.Observations)
	}

	// A harness that never reports limits has no observation.
	quiet := t.TempDir()
	write(t, filepath.Join(quiet, "sessions", "2026", "12", "10", "rollout-2026-12-10T10-00-00-"+idA+".jsonl"),
		codexMeta(t, idA, work)+codexAsk(t, brief(task))+codexUsage(t, "resp_1", "m", at, 1, 0, 1), usageNow)
	if result := usageOf(t, NewCodex(quiet), work); len(result.Observations) != 0 || len(result.Records) != 1 {
		t.Fatalf("quiet %+v", result)
	}
	if _, err := NewCodex("relative").Usage(t.Context(), UsageQuery{}); err == nil {
		t.Fatal("a relative store is not read")
	}
}

// A file replaced by a FIFO or removed after listing is not read.
func TestUsageOpensOnlyRegularFiles(t *testing.T) {
	root := t.TempDir()
	ok(t, syscall.Mkfifo(filepath.Join(root, "fifo"), 0o600))
	write(t, filepath.Join(root, "file"), "x\n", usageNow)
	listed, err := os.Lstat(filepath.Join(root, "file"))
	ok(t, err)
	s := newStore(root)
	sc, err := s.startScan(t.Context(), usage.ClaudeLines, parseClaude)
	ok(t, err)
	for _, name := range []string{"missing", "fifo"} {
		if s.readUsage(sc, name, listed, false) != nil || tailLimits(sc.root, name) != nil {
			t.Fatalf("%s was read", name)
		}
	}
	if result := s.finish(sc); len(result.Records) != 0 {
		t.Fatalf("read %+v", result)
	}
}

func TestReadUsageMergesSources(t *testing.T) {
	claudeRoot, codexRoot, work := t.TempDir(), t.TempDir(), "/work/repo"
	at := usageNow.Add(-time.Hour)
	claudeFile(t, claudeRoot, work, idA, usageNow, claudeUser(t, work, brief(task), nil)+claudeUsage(t, "msg_1", "m", at, 1, 1, 1))
	write(t, filepath.Join(codexRoot, "sessions", "2026", "12", "10", "rollout-2026-12-10T10-00-00-"+idA+".jsonl"),
		codexMeta(t, idA, work)+codexAsk(t, brief(task))+codexUsage(t, "resp_1", "m", at, 1, 0, 1), usageNow)
	q := UsageQuery{Dirs: []string{work}, From: usageNow.Add(-time.Hour * 24)}
	result, err := ReadUsage(t.Context(), []UsageSource{NewClaude(claudeRoot), NewCodex(codexRoot), NewCodex("")}, q)
	ok(t, err)
	if len(result.Records) != 2 || result.Stats.Files != 2 {
		t.Fatalf("merged %+v", result)
	}
	if _, err := ReadUsage(t.Context(), []UsageSource{NewClaude(""), NewCodex("")}, q); err == nil {
		t.Fatal("every source failed")
	}
}
