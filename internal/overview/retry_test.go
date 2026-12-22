package overview

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/contribyard/shipit/internal/tracking"
)

func TestBoardRetryAndPrerequisiteMarkers(t *testing.T) {
	m := New(t.Context(), newInteractionFixture(t), owner, false)
	m.clock = func() time.Time { return time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC) }
	for _, tc := range []struct{ card, want string }{
		{`{"task_id":"retrying","title":"Retry candidate","status":"queued","retry":{"attempt":1,"limit":5,"not_before":"2026-12-11T00:03:00Z"}}`, "retry 1/5 · in 3m"},
		{`{"task_id":"retrying","title":"Retry candidate","status":"queued","retry":{"attempt":3,"limit":10,"not_before":"2026-12-11T01:00:00Z"}}`, "retry 3/10 · in 1h"},
		{`{"task_id":"retrying","title":"Retry candidate","status":"queued","retry":{"attempt":1,"limit":5,"not_before":"2026-12-11T00:00:09.100Z"}}`, "retry 1/5 · in 10s"},
		{`{"task_id":"retrying","title":"Retry candidate","status":"queued","retry":{"attempt":1,"limit":5,"not_before":"2026-12-11T00:00:59Z"}}`, "retry 1/5 · in 59s"},
		{`{"task_id":"blocked","title":"Blocked candidate","status":"blocked","prerequisite_wait":"1f4bd914 · failed"}`, "waits 1f4bd914 · failed"},
	} {
		var card tracking.OverviewCard
		if err := json.Unmarshal([]byte(tc.card), &card); err != nil {
			t.Fatal(err)
		}
		line := m.cardLine(boardCard{card, tracking.PhaseBuild}, labelForStatus(card.Status))
		contains(t, line, tc.want)
		if strings.Contains(line, "1m0s") {
			t.Fatalf("inconsistent minute format: %s", line)
		}
	}
}

func TestBoardManualRetry(t *testing.T) {
	f := newInteractionFixture(t)
	m := New(t.Context(), f, owner, false)
	m.selection.phase = 2
	board := func(status tracking.Status) {
		m.save(loaded{location: m.selection, board: tracking.OverviewSnapshot{Cards: []tracking.OverviewCard{
			{TaskID: f.value.ID, Revision: f.value.Revision, Title: f.value.Title, Status: status},
		}}})
	}
	key(m, 'R', tea.ModShift)
	if m.menu != nil {
		t.Fatal("requeue offered without a snapshot")
	}
	board(tracking.StatusQueued)
	key(m, 'R', tea.ModShift)
	contains(t, visible(m), "Requeue in Shaping · only failed or complete cards")
	if key(m, '1', 0); m.menu.chosen {
		t.Fatal("requeue offered on a queued card")
	}
	key(m, tea.KeyEscape, 0)
	board(tracking.StatusFailed)
	f.value.Status = tracking.StatusFailed
	key(m, 'R', tea.ModShift)
	key(m, '1', 0)
	cmd := key(m, 'y', 0)
	if cmd == nil {
		t.Fatalf("requeue unavailable on failed card for %q", (tea.KeyPressMsg{Code: 'R', Mod: tea.ModShift}).String())
	}
	if key(m, 'R', tea.ModShift); m.menu != nil {
		t.Fatal("menu opened while a write was pending")
	}
	feed(m, settle(cmd))
	contains(t, visible(m), "✓ Original task queued in Shaping · retry state reset")
	m.Update(refreshTick{})
	contains(t, visible(m), "✓ Original task queued")
	key(m, 'r', 0)
	if m.result != "" {
		t.Fatal("result line survived the next key")
	}
	if len(f.writes) != 1 {
		t.Fatalf("retry writes: %+v", f.writes)
	}
	got := f.writes[0]
	if got.at.owner != owner || got.at.task != f.value.ID || got.revision != f.value.Revision ||
		got.move.Status != tracking.StatusQueued || got.move.Phase != f.value.Phase || got.move.Actor != "overview" {
		t.Fatalf("retry did not use fenced same-phase move: %+v (%+v)", got, got.move)
	}
	// A reply for another project leaves the board alone.
	m.triggerPending = true
	if _, cmd := m.Update(triggerDone{trigger: trigger{owner: another}}); cmd != nil || m.triggerPending || m.result != "" {
		t.Fatal("another project's reply changed the board")
	}
}

func TestBoardRetryMinuteBoundary(t *testing.T) {
	m := New(t.Context(), newInteractionFixture(t), owner, false)
	m.clock = func() time.Time { return time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC) }
	for _, test := range []struct {
		delay time.Duration
		want  string
	}{
		{59 * time.Second, "59s"}, {59*time.Second + time.Nanosecond, "1m"}, {time.Minute, "1m"},
	} {
		card := boardCard{tracking.OverviewCard{
			Status: tracking.StatusQueued,
			Retry:  tracking.AutopilotRetry{Attempt: 1, Limit: 5, NotBefore: m.now().Add(test.delay)},
		}, tracking.PhaseBuild}
		got := m.cardSchedulingMark(card)
		if !strings.HasSuffix(got, "in "+test.want) {
			t.Fatalf("%s: %q, want %q", test.delay, got, test.want)
		}
	}
}
