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
		{`{"task_id":"retrying","title":"Retry candidate","status":"queued","retry":{"attempt":1,"limit":5,"not_before":"2026-12-11T00:03:00Z"}}`, "retry 2/5 · in 3m"},
		{`{"task_id":"retrying","title":"Retry candidate","status":"queued","retry":{"attempt":3,"limit":10,"not_before":"2026-12-11T01:00:00Z"}}`, "retry 4/10 · in 1h"},
		{`{"task_id":"retrying","title":"Retry candidate","status":"queued","retry":{"attempt":1,"limit":5,"not_before":"2026-12-11T00:00:09.100Z"}}`, "retry 2/5 · in 10s"},
		{`{"task_id":"blocked","title":"Blocked candidate","status":"blocked","prerequisite_wait":"1f4bd914 · failed"}`, "waits 1f4bd914 · failed"},
	} {
		var card tracking.OverviewCard
		if err := json.Unmarshal([]byte(tc.card), &card); err != nil {
			t.Fatal(err)
		}
		contains(t, m.cardLine(boardCard{card, tracking.PhaseBuild}), tc.want)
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
	if cmd := key(m, 'R', tea.ModShift); cmd != nil {
		t.Fatal("retry offered without a snapshot")
	}
	board(tracking.StatusQueued)
	if cmd := key(m, 'R', tea.ModShift); cmd != nil {
		t.Fatal("retry offered on a queued card")
	}
	board(tracking.StatusFailed)
	f.value.Status = tracking.StatusFailed
	cmd := key(m, 'R', tea.ModShift)
	if cmd == nil {
		t.Fatalf("retry unavailable on failed card for %q", (tea.KeyPressMsg{Code: 'R', Mod: tea.ModShift}).String())
	}
	if duplicate := key(m, 'R', tea.ModShift); duplicate != nil {
		t.Fatal("retry accepted while a write was pending")
	}
	m.Update(cmd())
	contains(t, visible(m), "Card queued")
	if len(f.writes) != 1 {
		t.Fatalf("retry writes: %+v", f.writes)
	}
	got := f.writes[0]
	if got.at.owner != owner || got.at.task != f.value.ID || got.revision != f.value.Revision ||
		got.move.Status != tracking.StatusQueued || got.move.Phase != f.value.Phase || got.move.Actor == "" {
		t.Fatalf("retry did not use fenced same-phase move: %+v (%+v)", got, got.move)
	}
	_, help := m.helpKeys()
	if !strings.Contains(strings.Join(help, " "), "Retry") {
		t.Fatal("missing board retry help")
	}
}
