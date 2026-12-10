package daemon

import (
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/harness"
	"github.com/contribyard/shipit/internal/store"
	"github.com/contribyard/shipit/internal/tracking"
	"github.com/contribyard/shipit/internal/usage"
)

// claudeUsageFrame is an assistant message with the usage Claude reports.
func claudeUsageFrame(t *testing.T, index int, id string, in, out, read int64) string {
	return claudeFrame(t, index, "assistant", map[string]any{"parent_tool_use_id": nil,
		"message": map[string]any{"id": id, "type": "message", "role": "assistant", "model": claudeFixtureModel,
			"content": []map[string]any{{"type": "text", "text": "fixture"}},
			"usage":   map[string]any{"input_tokens": in, "cache_creation_input_tokens": 1, "cache_read_input_tokens": read, "output_tokens": out}}})
}

func claudeLimitFrame(t *testing.T, index int, kind string, utilization float64, resets time.Time) string {
	return claudeFrame(t, index, "rate_limit_event", map[string]any{"rate_limit_info": map[string]any{
		"status": "allowed", "rateLimitType": kind, "utilization": utilization, "resetsAt": resets.Unix()}})
}

type usageRunFixture struct {
	*resourceFixture
	runner *Runner
}

// execute runs a synthetic harness that replays output, so the daemon
// records it as the run's stdout artifact in real bbolt.
func (f usageRunFixture) execute(t *testing.T, title, adapter, output string) tracking.HarnessExecution {
	t.Helper()
	run := f.run(t, title)
	_, err := f.resources.Acquire(t.Context(), f.owner, run.ID, f.repo, f.commit, nil)
	resourceOK(t, err)
	stream := filepath.Join(t.TempDir(), "stdout")
	resourceOK(t, os.WriteFile(stream, []byte(output), 0600))
	var invocation harness.Invocation
	if adapter == "claude" {
		invocation, err = claudeFixture(t, "/bin/cat "+codexShellLiteral(stream)+"\n").Invocation(
			harness.ClaudeRequest{Model: claudeFixtureModel, Prompt: "fixture", Timeout: 4 * time.Second})
	} else {
		invocation, err = codexFixture(t, "/bin/cat >/dev/null\n/bin/cat "+codexShellLiteral(stream)+"\n").Invocation(
			harness.CodexRequest{Prompt: "inspect", Timeout: 5 * time.Second})
	}
	resourceOK(t, err)
	got, err := f.runner.Execute(t.Context(), f.owner, run.ID, run.Revision, invocation, nil)
	resourceOK(t, err)
	if got.Completion == nil || got.Completion.Stdout.Artifact == nil {
		t.Fatalf("no recorded stdout: %+v", got.Completion)
	}
	return got
}

func usageQuery(t *testing.T, f usageRunFixture) (UsageRunsQuery, jsontext.Value) {
	t.Helper()
	// The fixture's ledger clock.
	clock := time.Date(2026, 8, 4, 14, 0, 0, 0, time.UTC)
	q := UsageRunsQuery{ProjectID: f.owner, From: clock.Add(-time.Hour), To: clock.Add(time.Minute)}
	raw, err := json.Marshal(q)
	resourceOK(t, err)
	return q, raw
}

func TestRunUsageReadsRecordedManagedOutput(t *testing.T) {
	f := usageRunFixture{resourceFixture: newResourceFixture(t)}
	runner, err := NewRunner(f.resources)
	resourceOK(t, err)
	f.runner = runner
	resets := time.Now().Add(2 * time.Hour).Truncate(time.Second).UTC()
	claudeOutput := claudeInit(t, 1, "/owned", claudeFixtureModel, "dontAsk") +
		claudeLimitFrame(t, 2, "five_hour", 0.3, resets) +
		claudeUsageFrame(t, 3, "msg_usage", 10, 4, 100) +
		claudeUsageFrame(t, 4, "msg_usage", 10, 4, 100) +
		claudeLimitFrame(t, 5, "five_hour", 0.42, resets) +
		claudeResult(t, 6, 0, "success", nil)
	claude := f.execute(t, "claude usage", "claude", claudeOutput)
	codex := f.execute(t, "codex usage", "codex", codexFixtureStart+codexFixtureComplete)

	q, raw := usageQuery(t, f)
	value, code := dispatchTracking(t.Context(), f.local, request{Method: usageRunsMethod, Params: raw}, Config{DataDir: f.data})
	if code != "" {
		t.Fatalf("usage runs failed: %s", code)
	}
	out := value.(usage.RunOutput)
	if !validRunOutput(out) || len(out.Records) != 2 || out.Stats != (usage.Stats{Runs: 2, Records: 2, Duplicates: 1}) {
		t.Fatalf("run usage %+v", out)
	}
	slices.SortFunc(out.Records, func(a, b usage.Record) int { return strings.Compare(a.Harness, b.Harness) })
	want := []usage.Record{
		{Harness: usage.Claude, Session: claudeFixtureSession, ID: "msg_usage", Model: claudeFixtureModel, At: claude.FinishedAt,
			Counts: usage.Counts{Input: 11, Output: 4, CacheRead: 100}},
		{Harness: usage.Codex, Session: codexFixtureThread, Turn: 1, At: codex.FinishedAt, Counts: usage.Counts{Input: 15, Output: 7}},
	}
	for i := range want {
		if !out.Records[i].At.Equal(want[i].At) {
			t.Fatalf("record %d at %v, want %v", i, out.Records[i].At, want[i].At)
		}
		out.Records[i].At = want[i].At
		if out.Records[i] != want[i] {
			t.Fatalf("record %d %+v, want %+v", i, out.Records[i], want[i])
		}
	}
	// The run's latest report of each window stands.
	if len(out.Observations) != 1 || out.Observations[0].UsedPercent != 42 || !out.Observations[0].ResetsAt.Equal(resets) {
		t.Fatalf("observations %+v", out.Observations)
	}

	// Bounds: the newest run only, and at most one record.
	defer func(runs, records int) { maxUsageRuns, maxUsageRecords = runs, records }(maxUsageRuns, maxUsageRecords)
	maxUsageRuns = 1
	bounded, err := readRunUsage(t.Context(), f.local, f.data, q)
	resourceOK(t, err)
	if !bounded.Stats.Truncated || bounded.Stats.Runs != 1 {
		t.Fatalf("run bound %+v", bounded.Stats)
	}
	maxUsageRuns, maxUsageRecords = 200, 1
	bounded, err = readRunUsage(t.Context(), f.local, f.data, q)
	resourceOK(t, err)
	if !bounded.Stats.Truncated || len(bounded.Records) != 1 || bounded.Stats.Records != 1 {
		t.Fatalf("record bound %+v", bounded.Stats)
	}
	maxUsageRecords = 8000

	// An invalid window, a missing data directory and unreadable records.
	bad := q
	bad.To = bad.From
	raw, err = json.Marshal(bad)
	resourceOK(t, err)
	if _, code := dispatchTracking(t.Context(), f.local, request{Method: usageRunsMethod, Params: raw}, Config{DataDir: f.data}); code != codeInvalidInput {
		t.Fatalf("invalid window: %s", code)
	}
	if _, err := readRunUsage(t.Context(), f.local, "", q); !errors.Is(err, tracking.ErrInvalid) {
		t.Fatalf("missing data directory: %v", err)
	}
	// A recorded output whose artifact cannot be read is skipped.
	missing := claude
	missing.RunID = tracking.RunID("run_" + strings.Repeat("f", 32))
	missing.Completion.Stdout.Artifact = &tracking.ArtifactVersion{ID: tracking.ArtifactID("art_" + strings.Repeat("e", 32)), Version: 1}
	row, err := json.Marshal(missing)
	resourceOK(t, err)
	namespace := "execution.harness." + string(f.owner)
	resourceOK(t, f.db.Write([]store.Change{{Namespace: namespace, Key: string(missing.RunID), Value: row}}, []store.NewEvent{{Namespace: "fixture.usage"}}))
	skipped, err := readRunUsage(t.Context(), f.local, f.data, q)
	resourceOK(t, err)
	if skipped.Stats.Skipped != 1 || len(skipped.Records) != 2 {
		t.Fatalf("unreadable artifact %+v", skipped.Stats)
	}
	resourceOK(t, f.db.Write([]store.Change{{Namespace: namespace, Key: string(missing.RunID), Value: []byte(`{"bad":1}`)}}, []store.NewEvent{{Namespace: "fixture.usage"}}))
	if _, err := readRunUsage(t.Context(), f.local, f.data, q); !errors.Is(err, store.ErrCorrupt) {
		t.Fatalf("corrupt record: %v", err)
	}
	// A canceled request stops before reading any output.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	resourceOK(t, f.db.Write([]store.Change{{Namespace: namespace, Key: string(missing.RunID), Delete: true}}, []store.NewEvent{{Namespace: "fixture.usage"}}))
	if canceled, err := readRunUsage(ctx, f.local, f.data, q); err != nil || !canceled.Stats.Truncated || len(canceled.Records) != 0 {
		t.Fatalf("canceled %+v %v", canceled, err)
	}
}

func TestRunUsageClient(t *testing.T) {
	if _, err := (Client{}).QueryRunUsage(t.Context(), UsageRunsQuery{ProjectID: projectOne}); !errors.Is(err, tracking.ErrInvalid) {
		t.Fatalf("invalid query reached the socket: %v", err)
	}
	cfg := layout(t)
	cancel, result := start(t, cfg)
	defer func() { cancel(); stopped(t, result) }()
	now := time.Now()
	out, err := Client{RuntimeDir: cfg.RuntimeDir}.QueryRunUsage(t.Context(), UsageRunsQuery{ProjectID: projectOne, From: now.Add(-time.Hour), To: now})
	check(t, err)
	if len(out.Records) != 0 || len(out.Observations) != 0 || out.Stats != (usage.Stats{}) {
		t.Fatalf("empty project %+v", out)
	}

	good := usage.Record{Harness: usage.Codex, ID: "r", At: now, Counts: usage.Counts{Input: 1}}
	window := usage.Observation{Harness: usage.Codex, Window: usage.Week, UsedPercent: 1, ResetsAt: now, At: now}
	valid := usage.RunOutput{Records: []usage.Record{good}, Observations: []usage.Observation{window}, Stats: usage.Stats{Records: 1}}
	if !validRunOutput(valid) {
		t.Fatal("a valid reply was rejected")
	}
	for i, change := range []func(*usage.RunOutput){
		func(r *usage.RunOutput) { r.Records = nil },
		func(r *usage.RunOutput) { r.Observations = nil },
		func(r *usage.RunOutput) { r.Stats.Records = 2 },
		func(r *usage.RunOutput) { r.Stats.Files = 1 },
		func(r *usage.RunOutput) { r.Stats.Runs = -1 },
		func(r *usage.RunOutput) { r.Stats.Duplicates = -1 },
		func(r *usage.RunOutput) { r.Stats.Malformed = -1 },
		func(r *usage.RunOutput) { r.Stats.Oversized = -1 },
		func(r *usage.RunOutput) { r.Stats.Skipped = -1 },
		func(r *usage.RunOutput) { r.Records = []usage.Record{{Harness: "other"}} },
		func(r *usage.RunOutput) { r.Observations = []usage.Observation{{Harness: "other"}} },
	} {
		reply := valid
		reply.Records, reply.Observations = slices.Clone(valid.Records), slices.Clone(valid.Observations)
		change(&reply)
		if validRunOutput(reply) {
			t.Fatalf("change %d was accepted", i)
		}
	}
	defer func(n int) { maxUsageRecords = n }(maxUsageRecords)
	maxUsageRecords = 0
	if validRunOutput(valid) {
		t.Fatal("an oversized reply was accepted")
	}
}
