package conversations

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

func TestManagedCodexSession(t *testing.T) {
	root := t.TempDir()
	c := NewCodex(root)
	work, prompt := "/repo/worktree", "Shipit task with exact run envelope\nand instructions."
	at := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	since, until := at.Add(-time.Second), at.Add(time.Minute)
	check := func(ctx context.Context, want string) {
		t.Helper()
		if got := c.ManagedSession(ctx, work, prompt, since, until); got != want {
			t.Fatalf("session = %q, want %q", got, want)
		}
	}
	add := func(day, fileID, id, dir, text string, started time.Time) {
		codexFile(t, root, day, "rollout-"+fileID+".jsonl", until, meta(id, dir, started.Format(time.RFC3339Nano)), codexUser(text))
	}
	if got := NewCodex(filepath.Join(root, "absent")).ManagedSession(t.Context(), work, prompt, since, until); got != "" {
		t.Fatalf("missing store returned %q", got)
	}
	codexFile(t, root, "2026/12/10", "other.jsonl", until, meta(idA, work, at.Format(time.RFC3339Nano)), codexUser(prompt))
	codexFile(t, root, "2026/12/10", "rollout-stale-"+idA+".jsonl", since.Add(-time.Hour), meta(idA, work, at.Format(time.RFC3339Nano)), codexUser(prompt))
	add("2026/12/09", idA, idA, work, prompt+" extra", at)
	add("2026/12/09", idB, idB, "/other", prompt, at)
	add("2026/12/09", idC, idC, work, prompt, at.Add(-time.Hour))
	add("2026/12/10", idB, idA, work, prompt, at)
	check(t.Context(), "")
	add("2026/12/09", idA, idA, work, prompt, at)
	check(t.Context(), idA)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	check(ctx, "")
	add("2026/12/10", idC, idC, work, prompt, at)
	check(t.Context(), "")
}
