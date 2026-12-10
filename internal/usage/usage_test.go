package usage

import (
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"
)

var t0 = time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

func equal[T comparable](t *testing.T, got, want T) {
	t.Helper()
	if got != want {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func line(v any) []byte {
	raw, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return raw
}

type m = map[string]any

func claudeAssistant(id, model string, at time.Time, in, create, read, out int64) []byte {
	return line(m{"type": "assistant", "timestamp": at.Format(time.RFC3339Nano), "sessionId": "s1", "cwd": "/w",
		"message": m{"id": id, "model": model, "role": "assistant", "content": []m{{"type": "text", "text": "x"}},
			"usage": m{"input_tokens": in, "cache_creation_input_tokens": create, "cache_read_input_tokens": read, "output_tokens": out,
				"cache_creation": m{"ephemeral_5m_input_tokens": 0}, "service_tier": "standard"}}})
}

func codexRecord(response, thread, model string, at time.Time, in, cached, out int64) []byte {
	return line(m{"timestamp": at.Format(time.RFC3339Nano), "ordinal": 3, "type": "token_usage_record", "payload": m{
		"thread_id": thread, "turn_id": "t1", "session_id": thread, "response_id": response, "model": model,
		"usage": m{"input_tokens": in, "cached_input_tokens": cached, "cache_write_input_tokens": 0, "output_tokens": out,
			"reasoning_output_tokens": 1, "total_tokens": in + out}}})
}

func codexLimits(at time.Time, primary, secondary any) []byte {
	return line(m{"timestamp": at.Format(time.RFC3339Nano), "type": "event_msg", "payload": m{"type": "token_count", "info": nil,
		"rate_limits": m{"limit_id": "codex", "primary": primary, "secondary": secondary, "plan_type": "plus"}}})
}

func window(percent float64, minutes int, resets time.Time) m {
	return m{"used_percent": percent, "window_minutes": minutes, "resets_at": resets.Unix()}
}

func TestClaudeLines(t *testing.T) {
	p := NewParser(ClaudeLines, t0)
	rec, obs, ok := p.Line(claudeAssistant("msg_1", "claude-opus-5-5", t0.Add(-time.Hour), 10, 5, 100, 7))
	if !ok || rec == nil || obs != nil {
		t.Fatalf("assistant line: %v %v %v", rec, obs, ok)
	}
	want := Record{Harness: Claude, Session: "s1", ID: "msg_1", Model: "claude-opus-5-5", At: t0.Add(-time.Hour),
		Counts: Counts{Input: 15, Output: 7, CacheRead: 100}}
	equal(t, *rec, want)
	equal(t, rec.Total(), 122)

	// A stream-json line names its session in session_id and has no
	// timestamp: it takes the parser's time.
	stream := line(m{"type": "assistant", "session_id": "s2", "message": m{"id": "msg_2", "model": "claude-sonnet-5-5",
		"usage": m{"input_tokens": 1, "output_tokens": 2}}})
	rec, _, ok = p.Line(stream)
	if !ok || rec.At != t0 || rec.Session != "s2" || rec.Counts != (Counts{Input: 1, Output: 2}) {
		t.Fatalf("stream line: %+v %v", rec, ok)
	}

	// Other lines are not usage, and are not malformed.
	for _, raw := range [][]byte{
		line(m{"type": "user", "message": "plain text"}),
		line(m{"type": "system", "subtype": "init"}),
		line(m{"type": "cost-state", "totalCostUSD": 3}),
		// A synthetic message reports no tokens.
		claudeAssistant("msg_3", "<synthetic>", t0, 0, 0, 0, 0),
		// A rate-limit event for a window Shipit does not show.
		line(m{"type": "rate_limit_event", "rate_limit_info": m{"status": "allowed", "rateLimitType": "seven_day_opus", "utilization": 0.5, "resetsAt": t0.Unix()}}),
		// No utilization: the window is unknown.
		line(m{"type": "rate_limit_event", "rate_limit_info": m{"status": "allowed", "rateLimitType": "five_hour", "resetsAt": t0.Unix()}}),
		line(m{"type": "rate_limit_event", "rate_limit_info": m{"status": "allowed", "rateLimitType": "five_hour", "utilization": 0.5}}),
	} {
		rec, obs, ok := p.Line(raw)
		if !ok || rec != nil || obs != nil {
			t.Fatalf("%s: %v %v %v", raw, rec, obs, ok)
		}
	}

	for _, raw := range [][]byte{
		[]byte("{not json"),
		[]byte(`{"type": 3}`),
		[]byte(`["assistant"]`),
		line(m{"type": "assistant", "message": "text"}),
		line(m{"type": "assistant", "message": m{"id": "", "usage": m{"input_tokens": 1, "output_tokens": 1}}}),
		line(m{"type": "assistant", "message": m{"id": "has space", "usage": m{"input_tokens": 1, "output_tokens": 1}}}),
		line(m{"type": "assistant", "message": m{"id": "msg", "model": "m"}}),
		line(m{"type": "assistant", "message": m{"id": "msg", "usage": m{"output_tokens": 1}}}),
		line(m{"type": "assistant", "message": m{"id": "msg", "usage": m{"input_tokens": -1, "output_tokens": 1}}}),
		line(m{"type": "assistant", "message": m{"id": "msg", "usage": m{"input_tokens": 1, "output_tokens": 1, "cache_read_input_tokens": int64(1) << 41}}}),
		line(m{"type": "assistant", "timestamp": "yesterday", "message": m{"id": "msg", "usage": m{"input_tokens": 1, "output_tokens": 1}}}),
		line(m{"type": "rate_limit_event", "rate_limit_info": "allowed"}),
		line(m{"type": "rate_limit_event", "rate_limit_info": m{"rateLimitType": "five_hour", "utilization": -0.1, "resetsAt": t0.Unix()}}),
		line(m{"type": "rate_limit_event", "rate_limit_info": m{"rateLimitType": "five_hour", "utilization": 11, "resetsAt": t0.Unix()}}),
		line(m{"type": "rate_limit_event", "rate_limit_info": m{"rateLimitType": "five_hour", "utilization": 0.1, "resetsAt": -5}}),
	} {
		if rec, obs, ok := p.Line(raw); ok || rec != nil || obs != nil {
			t.Fatalf("%s should be malformed: %v %v", raw, rec, obs)
		}
	}

	// A model name outside the accepted characters reads as unknown.
	rec, _, _ = p.Line(claudeAssistant("msg_4", "\x1b[31mred", t0, 1, 0, 0, 1))
	equal(t, rec.Model, "")

	rec, obs, ok = p.Line(line(m{"type": "rate_limit_event", "rate_limit_info": m{"status": "allowed_warning",
		"rateLimitType": "seven_day", "utilization": 0.861, "resetsAt": t0.Add(48 * time.Hour).Unix()}}))
	if !ok || rec != nil || len(obs) != 1 {
		t.Fatalf("rate limit: %v %v %v", rec, obs, ok)
	}
	equal(t, obs[0], Observation{Harness: Claude, Window: Week, UsedPercent: obs[0].UsedPercent, ResetsAt: t0.Add(48 * time.Hour), At: t0})
	if math.Abs(obs[0].UsedPercent-86.1) > 1e-9 {
		t.Fatalf("utilization is a fraction: %v", obs[0].UsedPercent)
	}
	_, obs, _ = p.Line(line(m{"type": "rate_limit_event", "rate_limit_info": m{"rateLimitType": "five_hour", "utilization": 0.25, "resetsAt": t0.Add(time.Hour).Unix()}}))
	equal(t, obs[0].Window, FiveHour)
}

func TestCodexRollout(t *testing.T) {
	p := NewParser(CodexRollout, t0)
	rec, _, ok := p.Line(codexRecord("resp_1", "th1", "gpt-5-codex", t0, 100, 60, 9))
	if !ok || rec == nil {
		t.Fatal("record", ok)
	}
	equal(t, *rec, Record{Harness: Codex, Session: "th1", ID: "resp_1", Model: "gpt-5-codex", At: t0, Counts: Counts{Input: 40, Output: 9, CacheRead: 60}})

	// An empty model takes the rollout's latest turn context.
	rec, _, _ = p.Line(codexRecord("resp_2", "th1", "", t0, 1, 0, 1))
	equal(t, rec.Model, "")
	_, _, ok = p.Line(line(m{"timestamp": t0.Format(time.RFC3339), "type": "turn_context", "payload": m{"turn_id": "t2", "model": "gpt-6", "cwd": "/w"}}))
	equal(t, ok, true)
	rec, _, _ = p.Line(codexRecord("resp_3", "th1", "", t0, 1, 0, 1))
	equal(t, rec.Model, "gpt-6")
	rec, _, _ = p.Line(codexRecord("resp_4", "th1", "gpt-5", t0, 1, 0, 1))
	equal(t, rec.Model, "gpt-5")

	rec, obs, ok := p.Line(codexLimits(t0, window(86, 10080, t0.Add(53*time.Hour)), window(12.5, 300, t0.Add(2*time.Hour))))
	if !ok || rec != nil || len(obs) != 2 {
		t.Fatalf("limits: %v %v %v", rec, obs, ok)
	}
	equal(t, obs[0], Observation{Harness: Codex, Window: Week, UsedPercent: 86, ResetsAt: t0.Add(53 * time.Hour), At: t0})
	equal(t, obs[1], Observation{Harness: Codex, Window: FiveHour, UsedPercent: 12.5, ResetsAt: t0.Add(2 * time.Hour), At: t0})
	// A harness that never reports limits, or reports a window Shipit does
	// not show, yields no observation.
	for _, raw := range [][]byte{
		codexLimits(t0, nil, nil),
		codexLimits(t0, window(10, 60, t0), nil),
		line(m{"timestamp": t0.Format(time.RFC3339), "type": "event_msg", "payload": m{"type": "token_count", "info": m{}}}),
		line(m{"timestamp": t0.Format(time.RFC3339), "type": "event_msg", "payload": m{"type": "agent_message", "message": 3}}),
		line(m{"timestamp": t0.Format(time.RFC3339), "type": "session_meta", "payload": m{"id": "x"}}),
		line(m{"timestamp": t0.Format(time.RFC3339), "type": "turn_context", "payload": m{"model": ""}}),
	} {
		if rec, obs, ok := p.Line(raw); !ok || rec != nil || obs != nil {
			t.Fatalf("%s: %v %v %v", raw, rec, obs, ok)
		}
	}
	for _, raw := range [][]byte{
		[]byte("nope"),
		line(m{"type": "token_usage_record", "timestamp": t0.Format(time.RFC3339), "payload": "x"}),
		line(m{"type": "token_usage_record", "timestamp": "later", "payload": m{"response_id": "r", "usage": m{"input_tokens": 1, "cached_input_tokens": 0, "output_tokens": 1}}}),
		line(m{"type": "token_usage_record", "timestamp": t0.Format(time.RFC3339), "payload": m{"response_id": "", "usage": m{"input_tokens": 1, "cached_input_tokens": 0, "output_tokens": 1}}}),
		line(m{"type": "token_usage_record", "timestamp": t0.Format(time.RFC3339), "payload": m{"response_id": "r", "usage": m{"input_tokens": 1, "output_tokens": 1}}}),
		codexRecord("r", "th", "m", t0, 5, 6, 1),
		codexRecord("r", "th", "m", t0, 5, 1, -1),
		line(m{"type": "turn_context", "timestamp": t0.Format(time.RFC3339), "payload": "x"}),
		line(m{"type": "event_msg", "timestamp": t0.Format(time.RFC3339), "payload": "x"}),
		line(m{"type": "event_msg", "timestamp": t0.Format(time.RFC3339), "payload": m{"type": "token_count", "rate_limits": "x"}}),
		line(m{"type": "event_msg", "timestamp": "soon", "payload": m{"type": "token_count", "rate_limits": m{"primary": window(1, 300, t0)}}}),
		codexLimits(t0, m{"used_percent": -1, "window_minutes": 300, "resets_at": t0.Unix()}, nil),
		codexLimits(t0, m{"used_percent": 1, "window_minutes": 300, "resets_at": 0}, nil),
		codexLimits(t0, m{"used_percent": 1, "window_minutes": 300}, nil),
	} {
		if rec, obs, ok := p.Line(raw); ok || rec != nil || obs != nil {
			t.Fatalf("%s should be malformed: %v %v", raw, rec, obs)
		}
	}
}

func TestCodexExec(t *testing.T) {
	p := NewParser(CodexExec, t0)
	turn := line(m{"type": "turn.completed", "usage": m{"input_tokens": 30, "cached_input_tokens": 20, "output_tokens": 4, "reasoning_output_tokens": 1}})
	if rec, _, ok := p.Line(turn); ok || rec != nil {
		t.Fatal("a turn before thread.started has no identity")
	}
	for _, raw := range [][]byte{
		line(m{"type": "thread.started", "thread_id": "th-exec"}),
		line(m{"type": "turn.started"}),
		line(m{"type": "item.completed", "item": m{"id": "i", "type": "agent_message", "text": "x"}}),
	} {
		if rec, obs, ok := p.Line(raw); !ok || rec != nil || obs != nil {
			t.Fatalf("%s: %v %v %v", raw, rec, obs, ok)
		}
	}
	rec, _, ok := p.Line(turn)
	if !ok || rec == nil {
		t.Fatal("turn")
	}
	equal(t, *rec, Record{Harness: Codex, Session: "th-exec", Turn: 1, At: t0, Counts: Counts{Input: 10, Output: 4, CacheRead: 20}})
	rec, _, _ = p.Line(turn)
	equal(t, rec.Turn, 2)
	for _, raw := range [][]byte{
		[]byte("{"),
		line(m{"type": "thread.started", "thread_id": ""}),
		line(m{"type": "turn.completed", "usage": "x"}),
		line(m{"type": "turn.completed", "usage": m{"input_tokens": 1, "cached_input_tokens": 2, "output_tokens": 1}}),
	} {
		if rec, _, ok := p.Line(raw); ok || rec != nil {
			t.Fatalf("%s should be malformed", raw)
		}
	}
}

func TestParseRunOutput(t *testing.T) {
	claude := strings.Join([]string{
		string(line(m{"type": "system", "subtype": "init", "session_id": "s"})),
		string(claudeAssistant("msg_a", "claude-opus-5-5", t0, 1, 0, 0, 1)),
		// The same message repeated per content block counts once.
		string(claudeAssistant("msg_a", "claude-opus-5-5", t0, 1, 0, 0, 1)),
		"not json",
		strings.Repeat("x", MaxLineBytes+1),
		string(line(m{"type": "rate_limit_event", "rate_limit_info": m{"rateLimitType": "five_hour", "utilization": 0.4, "resetsAt": t0.Add(time.Hour).Unix()}})),
		`{"type":"assistant"`, // an incomplete last line
	}, "\n")
	out := ParseRunOutput(Claude, []byte(claude), t0)
	equal(t, len(out.Records), 1)
	equal(t, len(out.Observations), 1)
	equal(t, out.Stats, Stats{Runs: 1, Records: 1, Duplicates: 1, Malformed: 2, Oversized: 1})

	codex := strings.Join([]string{
		string(line(m{"type": "thread.started", "thread_id": "th"})),
		string(line(m{"type": "turn.completed", "usage": m{"input_tokens": 3, "cached_input_tokens": 1, "output_tokens": 1, "reasoning_output_tokens": 0}})),
	}, "\n") + "\n"
	out = ParseRunOutput(Codex, []byte(codex), t0)
	equal(t, len(out.Records), 1)
	equal(t, out.Records[0].Key(), "codex\x00th\x00turn\x001")

	out = ParseRunOutput("synthetic", []byte(codex), t0)
	equal(t, out.Stats, Stats{})
}

func TestBuildDeduplicatesAndGroups(t *testing.T) {
	from, to := t0.Add(-30*24*time.Hour), t0
	opus := Record{Harness: Claude, Session: "s", ID: "msg_1", Model: "claude-opus-5-5", At: t0.Add(-time.Hour), Counts: Counts{2_100_000, 900_000, 24_800_000}}
	r := Build(Input{From: from, To: to, Now: t0, Records: []Record{
		opus,
		// The same message from a run artifact and a session file counts
		// once, keeping the larger copy.
		{Harness: Claude, Session: "s", ID: "msg_1", Model: "claude-opus-5-5", At: t0.Add(-time.Hour), Counts: Counts{1, 1, 1}},
		opus,
		{Harness: Claude, Session: "s", ID: "msg_2", Model: "claude-sonnet-5-5", At: t0.Add(-2 * time.Hour), Counts: Counts{1_400_000, 600_000, 11_400_000}},
		{Harness: Codex, Session: "th", ID: "resp_1", Model: "gpt-5-codex", At: t0.Add(-3 * time.Hour), Counts: Counts{1_800_000, 700_000, 14_400_000}},
		// A managed exec turn of a thread whose rollout was read is the
		// same usage again.
		{Harness: Codex, Session: "th", Turn: 1, At: t0, Counts: Counts{5, 5, 5}},
		// Outside the window.
		{Harness: Codex, Session: "old", ID: "resp_0", Model: "gpt-5", At: from.Add(-time.Second), Counts: Counts{9, 9, 9}},
		{Harness: Codex, Session: "late", ID: "resp_9", Model: "gpt-5", At: to, Counts: Counts{9, 9, 9}},
	}, Sources: Stats{Files: 2, Malformed: 1}})
	equal(t, r.Tokens.Total(), 58_100_000)
	equal(t, len(r.Tokens.Vendors), 2)
	anthropic, openai := r.Tokens.Vendors[0], r.Tokens.Vendors[1]
	equal(t, anthropic.Name, "Anthropic")
	equal(t, anthropic.Total(), 41_200_000)
	equal(t, len(anthropic.Models), 2)
	equal(t, anthropic.Models[0].Name, "claude-opus-5-5")
	equal(t, anthropic.Models[1].Name, "claude-sonnet-5-5")
	equal(t, openai.Name, "OpenAI")
	equal(t, len(openai.Models), 1)
	equal(t, r.Tokens.Sources, Stats{Files: 2, Records: 3, Duplicates: 3, Malformed: 1})
	equal(t, r.Tokens.From, from)
	equal(t, r.Tokens.Sum, r.Tokens.Total())

	// An exec turn whose thread has no session record counts, with an
	// unknown model; ties order by name.
	r = Build(Input{From: from, To: to, Now: t0, Records: []Record{
		{Harness: Codex, Session: "th", Turn: 1, At: t0.Add(-time.Minute), Counts: Counts{5, 5, 0}},
		{Harness: Codex, Session: "th2", ID: "r", Model: "b", At: t0.Add(-time.Minute), Counts: Counts{5, 5, 0}},
		{Harness: Claude, Session: "s", ID: "a", Model: "a", At: t0.Add(-time.Minute), Counts: Counts{1, 1, 0}},
		{Harness: Claude, Session: "s", ID: "a2", Model: "a", At: t0.Add(-time.Minute), Counts: Counts{1, 1, 0}},
	}})
	equal(t, r.Tokens.Vendors[0].Name, "OpenAI")
	equal(t, r.Tokens.Vendors[0].Models[0].Name, "b")
	equal(t, r.Tokens.Vendors[0].Models[1].Name, "unknown")
	equal(t, r.Tokens.Vendors[1].Name, "Anthropic")

	empty := Build(Input{From: from, To: to, Now: t0})
	if empty.Tokens.Vendors == nil || len(empty.Quota.Harnesses) != 2 || empty.Quota.Scope != "account" || empty.Quota.AsOf != t0 {
		t.Fatalf("empty report: %+v", empty)
	}
}

func TestQuotaStates(t *testing.T) {
	obs := []Observation{
		{Harness: Codex, Window: Week, UsedPercent: 70, ResetsAt: t0.Add(50 * time.Hour), At: t0.Add(-20 * time.Minute)},
		// The latest observation of a window wins.
		{Harness: Codex, Window: Week, UsedPercent: 86, ResetsAt: t0.Add(53 * time.Hour), At: t0.Add(-5 * time.Minute)},
		// A snapshot older than its reset is not current.
		{Harness: Codex, Window: FiveHour, UsedPercent: 99, ResetsAt: t0.Add(-time.Minute), At: t0.Add(-6 * time.Hour)},
		// Stale but not yet reset.
		{Harness: Claude, Window: FiveHour, UsedPercent: 52.7, ResetsAt: t0.Add(time.Hour), At: t0.Add(-3 * time.Hour)},
		// From the future: ignored.
		{Harness: Claude, Window: Week, UsedPercent: 31, ResetsAt: t0.Add(90 * time.Hour), At: t0.Add(2 * time.Minute)},
	}
	r := Build(Input{From: t0.Add(-time.Hour), To: t0, Now: t0, Observations: obs})
	equal(t, len(r.Quota.Harnesses), 2)
	claude, codex := r.Quota.Harnesses[0], r.Quota.Harnesses[1]
	equal(t, claude.Harness, Claude)
	equal(t, claude.Windows[0].Window, FiveHour)
	equal(t, claude.Windows[0].State, Stale)
	equal(t, *claude.Windows[0].UsedPercent, 52.7)
	equal(t, claude.Windows[0].ObservedAt, t0.Add(-3*time.Hour))
	equal(t, claude.Windows[1].State, Unknown)
	if claude.Windows[1].UsedPercent != nil || !claude.Windows[1].ResetsAt.IsZero() {
		t.Fatal("an unknown window has no figures")
	}
	equal(t, codex.Windows[0].State, Unknown)
	equal(t, codex.Windows[1].State, Current)
	equal(t, *codex.Windows[1].UsedPercent, 86.0)

	// One warning per harness over the threshold, most used first.
	warnings := r.Warnings(50)
	equal(t, len(warnings), 2)
	equal(t, warnings[0], Warning{Harness: Codex, Window: Week, UsedPercent: 86, ResetsAt: t0.Add(53 * time.Hour), ObservedAt: t0.Add(-5 * time.Minute)})
	equal(t, warnings[1].Harness, Claude)
	equal(t, warnings[1].Stale, true)
	equal(t, len(r.Warnings(90)), 0)

	// The threshold compares the percentage as displayed, rounded down.
	for _, c := range []struct {
		percent float64
		warn    bool
	}{{79.9, false}, {80, true}, {80.1, true}} {
		r := Build(Input{Now: t0, Observations: []Observation{{Harness: Codex, Window: FiveHour, UsedPercent: c.percent, ResetsAt: t0.Add(time.Hour), At: t0}}})
		equal(t, len(r.Warnings(80)) == 1, c.warn)
	}
	// Two windows of one harness over the threshold make one row: the most used.
	r = Build(Input{Now: t0, Observations: []Observation{
		{Harness: Claude, Window: FiveHour, UsedPercent: 81, ResetsAt: t0.Add(time.Hour), At: t0},
		{Harness: Claude, Window: Week, UsedPercent: 95, ResetsAt: t0.Add(time.Hour), At: t0},
	}})
	warnings = r.Warnings(80)
	equal(t, len(warnings), 1)
	equal(t, warnings[0].Window, Week)
	// Equal percentages order by harness name.
	r = Build(Input{Now: t0, Observations: []Observation{
		{Harness: Codex, Window: FiveHour, UsedPercent: 90, ResetsAt: t0.Add(time.Hour), At: t0},
		{Harness: Claude, Window: FiveHour, UsedPercent: 90, ResetsAt: t0.Add(time.Hour), At: t0},
	}})
	warnings = r.Warnings(80)
	equal(t, warnings[0].Harness, Claude)
	equal(t, warnings[1].Harness, Codex)
}

func TestFormats(t *testing.T) {
	for _, c := range []struct {
		n    int64
		want string
	}{{0, "0"}, {999, "999"}, {1000, "1.0K"}, {940_200, "940.2K"}, {999_960, "1.0M"}, {58_100_000, "58.1M"}, {3_456_000_000, "3.5B"}, {2_000_000_000_000, "2000.0B"}} {
		equal(t, FormatCount(c.n), c.want)
	}
	for _, c := range []struct {
		d    time.Duration
		want string
	}{{-time.Minute, "<1m"}, {30 * time.Second, "<1m"}, {12 * time.Minute, "12m"}, {5*time.Hour + 12*time.Minute, "5h 12m"},
		{5 * time.Hour, "5h"}, {53 * time.Hour, "2d 5h"}, {48 * time.Hour, "2d"}} {
		equal(t, FormatDuration(c.d), c.want)
	}
	equal(t, FormatPercent(79.99), "79%")
	equal(t, FormatPercent(104.2), "104%")
	equal(t, HarnessName(Claude), "Claude")
	equal(t, HarnessName(Codex), "Codex")
	equal(t, Share(1, 3), "33%")
	equal(t, Share(2, 3), "67%")
	equal(t, Share(0, 0), "0%")
}

func TestValid(t *testing.T) {
	good := Record{Harness: Claude, Session: "s", ID: "msg", Model: "m", At: t0, Counts: Counts{1, 1, 1}}
	equal(t, good.Valid(), true)
	exec := Record{Harness: Codex, Session: "th", Turn: 1, At: t0, Counts: Counts{1, 0, 0}}
	equal(t, exec.Valid(), true)
	for i, r := range []Record{
		{Harness: "x", ID: "msg", At: t0, Counts: Counts{1, 1, 1}},
		{Harness: Claude, At: t0, Counts: Counts{1, 1, 1}},
		{Harness: Claude, Session: "s", Turn: 1, At: t0, Counts: Counts{1, 1, 1}},
		{Harness: Claude, ID: "msg", Counts: Counts{1, 1, 1}},
		{Harness: Claude, ID: "msg", At: t0},
		{Harness: Claude, ID: "msg", At: t0, Counts: Counts{-1, 1, 1}},
		{Harness: Claude, ID: "msg", Model: "bad model", At: t0, Counts: Counts{1, 1, 1}},
		{Harness: Codex, Session: "", Turn: 1, At: t0, Counts: Counts{1, 0, 0}},
		{Harness: Codex, ID: "r", Turn: 1, At: t0, Counts: Counts{1, 0, 0}},
	} {
		if r.Valid() {
			t.Fatalf("record %d should be invalid: %+v", i, r)
		}
	}
	o := Observation{Harness: Codex, Window: Week, UsedPercent: 5, ResetsAt: t0.Add(time.Hour), At: t0}
	equal(t, o.Valid(), true)
	for _, bad := range []Observation{
		{Harness: "x", Window: Week, ResetsAt: t0, At: t0},
		{Harness: Codex, Window: "day", ResetsAt: t0, At: t0},
		{Harness: Codex, Window: Week, UsedPercent: math.NaN(), ResetsAt: t0, At: t0},
		{Harness: Codex, Window: Week, UsedPercent: -1, ResetsAt: t0, At: t0},
		{Harness: Codex, Window: Week, At: t0},
		{Harness: Codex, Window: Week, ResetsAt: t0},
	} {
		if bad.Valid() {
			t.Fatalf("observation should be invalid: %+v", bad)
		}
	}
	var s Stats
	s.Add(Stats{Files: 1, Runs: 2, Records: 3, Duplicates: 4, Malformed: 5, Oversized: 6, Skipped: 7, Truncated: true})
	s.Add(Stats{Files: 1})
	equal(t, s, Stats{Files: 2, Runs: 2, Records: 3, Duplicates: 4, Malformed: 5, Oversized: 6, Skipped: 7, Truncated: true})
	equal(t, fmt.Sprint(s.Skipped+s.Malformed), "12")
}

// Copies that disagree keep the same record whatever order they arrive in.
func TestBetterIsOrderIndependent(t *testing.T) {
	base := Record{Harness: Claude, ID: "m", Model: "b", At: t0, Counts: Counts{1, 1, 1}}
	larger, earlier, named := base, base, base
	larger.Output = 5
	earlier.At = t0.Add(-time.Second)
	named.Model = "a"
	for _, c := range []struct{ a, b, want Record }{
		{base, larger, larger}, {larger, base, larger},
		{base, earlier, earlier}, {earlier, base, earlier},
		{base, named, named}, {named, base, named},
	} {
		equal(t, better(c.a, c.b), c.want)
	}
}

func TestUntrustedIdentities(t *testing.T) {
	p := NewParser(ClaudeLines, t0)
	rec, _, ok := p.Line(line(m{"type": "assistant", "sessionId": "two words", "message": m{"id": "msg", "usage": m{"input_tokens": 1, "output_tokens": 1}}}))
	if !ok || rec.Session != "" {
		t.Fatalf("an unsafe session ID is dropped: %+v", rec)
	}
	if _, _, ok := NewParser(CodexRollout, t0).Line([]byte(`{"type":"turn_context","timestamp":5}`)); ok {
		t.Fatal("a mistyped timestamp is malformed")
	}
}
