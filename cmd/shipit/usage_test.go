package main

import (
	"context"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/daemon"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/tracking"
	"github.com/contribyard/shipit/internal/usage"
)

// shipit metrics adds the tokens of the project's task conversations, from
// synthetic stores under the fixture root, and the account's quota. The
// stores are read and never written.
func TestMetricsCLITokensAndQuota(t *testing.T) {
	f := newCLIFixture(t)
	repo, linked := prepareOnboardingRepo(t, f)
	owner, err := project.Discover(t.Context(), repo)
	sessionOK(t, err)
	root, err := filepath.EvalSymlinks(repo)
	sessionOK(t, err)
	linkedRoot, err := filepath.EvalSymlinks(linked)
	sessionOK(t, err)
	stop := f.startDaemon(t, "daemon")
	defer stop(syscall.SIGTERM)
	onboard := f.command(t, append([]string{"init", "--no-service", "--name", "Usage Fixture"}, prepareOnboardingSkills(t, f)...)...)
	onboard.Dir = repo
	if got := runCommand(t, onboard); got.code != 0 {
		t.Fatalf("onboarding: %#v", got)
	}
	scope := []string{"--project-id", string(owner.ID)}
	task := successJSON[tracking.Task](t, f, append([]string{"task", "create", "--title", "Count tokens"}, scope...)...)

	now := time.Now().UTC()
	at := now.Add(-time.Hour).Format(time.RFC3339Nano)
	marker := "Shipit task " + string(task.ID) + " in project " + string(owner.ID)
	claudeLine := func(kind string, fields map[string]any) string {
		fields["type"], fields["timestamp"] = kind, at
		return storeLine(t, fields)
	}
	assistant := func(id, model string, in, out, read int64) string {
		return claudeLine("assistant", map[string]any{"sessionId": "s", "message": map[string]any{"id": id, "model": model, "role": "assistant",
			"usage": map[string]any{"input_tokens": in, "cache_creation_input_tokens": 0, "cache_read_input_tokens": read, "output_tokens": out}}})
	}
	projects := filepath.Join(f.root, "stores", "claude", "projects")
	ask := func(dir string) string {
		return claudeLine("user", map[string]any{"cwd": dir, "message": map[string]any{"role": "user", "content": "/shipit-build " + marker}})
	}
	// The task's session counts once per message; another directory's
	// session of the same task and a malformed line do not count.
	storeFile(t, filepath.Join(projects, claudeSlug(root), "11111111-1111-4111-8111-111111111111.jsonl"),
		ask(root)+assistant("msg_a", "claude-opus-5-5", 1000, 200, 30000)+assistant("msg_a", "claude-opus-5-5", 1000, 200, 30000)+"{broken\n",
		now.Add(-time.Minute))
	elsewhere := t.TempDir()
	storeFile(t, filepath.Join(projects, claudeSlug(elsewhere), "22222222-2222-4222-8222-222222222222.jsonl"),
		ask(elsewhere)+assistant("msg_b", "claude-opus-5-5", 9, 9, 9), now)
	resets := now.Add(53 * time.Hour)
	codexLine := func(kind string, payload map[string]any) string {
		return storeLine(t, map[string]any{"timestamp": at, "type": kind, "payload": payload})
	}
	storeFile(t, filepath.Join(f.root, "stores", "codex", "sessions", "2026", "12", "09", "rollout-2026-12-09T09-00-00-33333333-3333-4333-8333-333333333333.jsonl"),
		codexLine("session_meta", map[string]any{"id": "33333333-3333-4333-8333-333333333333", "cwd": linkedRoot})+
			codexLine("event_msg", map[string]any{"type": "user_message", "message": marker})+
			codexLine("token_usage_record", map[string]any{"thread_id": "th", "response_id": "resp_1", "model": "gpt-5-codex",
				"usage": map[string]any{"input_tokens": 5000, "cached_input_tokens": 4000, "output_tokens": 300}})+
			codexLine("event_msg", map[string]any{"type": "token_count", "rate_limits": map[string]any{"limit_id": "codex",
				"primary": map[string]any{"used_percent": 86.4, "window_minutes": 10080, "resets_at": resets.Unix()}}}),
		now.Add(-time.Minute))

	window := []string{"metrics", "--repo", repo, "--from", now.Add(-24 * time.Hour).Format(time.RFC3339), "--to", now.Format(time.RFC3339)}
	type result struct {
		ProjectID project.ID        `json:"project_id"`
		Tokens    usage.Tokens      `json:"tokens"`
		Quota     usage.QuotaReport `json:"quota"`
	}
	got := successJSON[result](t, f, window...)
	tokens := got.Tokens
	if got.ProjectID != owner.ID || tokens.Sum != 36500 || len(tokens.Vendors) != 2 ||
		tokens.Vendors[0].Name != "Anthropic" || tokens.Vendors[0].Counts != (usage.Counts{Input: 1000, Output: 200, CacheRead: 30000}) ||
		tokens.Vendors[1].Name != "OpenAI" || tokens.Vendors[1].Models[0].Name != "gpt-5-codex" ||
		tokens.Vendors[1].Counts != (usage.Counts{Input: 1000, Output: 300, CacheRead: 4000}) ||
		tokens.Sources.Files != 2 || tokens.Sources.Duplicates != 1 || tokens.Sources.Malformed != 1 || tokens.Sources.Runs != 0 {
		t.Fatalf("tokens %+v", tokens)
	}
	q := got.Quota
	if q.Scope != "account" || len(q.Harnesses) != 2 || q.Harnesses[0].Harness != usage.Claude || q.Harnesses[0].Windows[0].State != usage.Unknown {
		t.Fatalf("quota %+v", q)
	}
	// The report is an hour old, so it is stale but still current until it resets.
	week := q.Harnesses[1].Windows[1]
	if week.Window != usage.Week || week.State != usage.Stale || *week.UsedPercent != 86.4 || !week.ResetsAt.Equal(resets.Truncate(time.Second)) {
		t.Fatalf("codex week %+v", week)
	}

	human := f.call(t, window...)
	for _, want := range []string{"Tokens, task-attributed harness use: 36.5K total (2000 in, 500 out, 34000 cache reads).",
		"  Anthropic: 31200 total, 1000 in, 200 out, 30000 cache reads, 85% share.",
		"Skipped 1 malformed lines", "Quota, account-wide, as of", "  Claude 5h: unknown.", "  Codex week: 86% used, resets "} {
		if human.code != 0 || !strings.Contains(human.out, want) {
			t.Fatalf("human metrics lack %q: %+v", want, human)
		}
	}

	// The overview reads the same report over its 30-day window.
	reader := newUsageReader(daemon.Client{RuntimeDir: f.run}, func(name string) string {
		return map[string]string{"SHIPIT_CLAUDE_CONFIG_DIR": filepath.Join(f.root, "stores", "claude"),
			"SHIPIT_CODEX_HOME": filepath.Join(f.root, "stores", "codex")}[name]
	})
	report, err := reader.overview(t.Context(), owner.ID, now)
	sessionOK(t, err)
	if report.Tokens.Sum != tokens.Sum || !report.Tokens.From.Equal(now.Add(-30*24*time.Hour)) || len(report.Warnings(80)) != 1 {
		t.Fatalf("overview usage %+v", report)
	}
	// Without a daemon the report fails rather than showing partial tokens.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := reader.overview(ctx, owner.ID, now); err == nil {
		t.Fatal("a canceled read reported usage")
	}
}

func TestMetricsResultFormatsStalePartialQuota(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	report := usage.Build(usage.Input{From: now.Add(-time.Hour), To: now, Now: now,
		Records: []usage.Record{
			{Harness: usage.Claude, ID: "a", Model: "claude-opus-5-5", At: now.Add(-time.Minute), Counts: usage.Counts{Input: 1}},
			{Harness: usage.Claude, ID: "b", Model: "claude-sonnet-5-5", At: now.Add(-time.Minute), Counts: usage.Counts{Input: 3}},
		},
		Observations: []usage.Observation{{Harness: usage.Codex, Window: usage.FiveHour, UsedPercent: 12, ResetsAt: now.Add(time.Hour), At: now.Add(-time.Hour)}},
		Sources:      usage.Stats{Truncated: true}})
	text := formatMetricsResult(metricsResult{MetricsReport: tracking.MetricsReport{EvidenceWatermark: 1, SourceWatermark: 2},
		Tokens: report.Tokens, Quota: report.Quota})
	for _, want := range []string{"    claude-sonnet-5-5: 3 total", "    claude-opus-5-5: 1 total", "the totals are partial",
		"  Codex 5h: 12% used, resets 2026-12-10T13:00:00Z, observed 2026-12-10T11:00:00Z (stale)."} {
		if !strings.Contains(text, want) {
			t.Fatalf("missing %q in %s", want, text)
		}
	}
}
