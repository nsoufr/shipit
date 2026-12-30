package tracking

import (
	"context"
	json "encoding/json/v2"
	"strings"
	"testing"

	"github.com/contribyard/shipit/internal/flow"
	"github.com/contribyard/shipit/internal/project"

	"github.com/contribyard/shipit/internal/store"
)

func allPhaseCounts(backlog, shaping, build, qa, ship, tad int) map[Phase]int {
	return map[Phase]int{"overview": backlog + shaping + build + qa + ship + tad, PhaseBacklog: backlog, PhaseShaping: shaping, PhaseBuild: build, PhaseQA: qa, PhaseShip: ship, PhaseTAD: tad}
}

func TestOverviewPhaseCountsCoverEveryPage(t *testing.T) {
	local, db := backendFixture(t)
	owner := createProject(t, local, projectID(43))
	for i := 1; i <= overviewPageSize+1; i++ {
		task := Task{ID: taskID(i), ProjectID: owner.ID, Title: "Card", Revision: 1, Priority: P4,
			CreatedAt: fixtureTime, UpdatedAt: fixtureTime, Phase: PhaseBacklog, Status: StatusQueued}
		if i == overviewPageSize+1 {
			task.Phase = PhaseShaping
		}
		replaceEligibilityRow(t, db, taskNamespace(owner.ID), string(task.ID), fixtureJSON(t, task))
	}
	want := allPhaseCounts(overviewPageSize, 1, 0, 0, 0, 0)
	q := OverviewRequest{ProjectID: owner.ID, Phase: PhaseShaping}
	for range 2 {
		s, err := local.Overview(t.Context(), q)
		require(t, err)
		if !s.Matches(q) {
			t.Fatalf("snapshot with counts rejected: %+v", s.PhaseCounts)
		}
		assertEqual(t, s.PhaseCounts, want)
		q.After = s.Next
	}

	// The count is part of the explicit reply contract.
	raw, err := json.Marshal(OverviewSnapshot{PhaseCounts: want})
	require(t, err)
	if !strings.Contains(string(raw), `"phase_counts":{`) {
		t.Fatalf("counts are not published as phase_counts: %s", raw)
	}
	var legacy OverviewSnapshot
	require(t, json.Unmarshal([]byte(`{"project_id":"","phase":"","after":"","project_name":"x","as_of":"2026-01-01T00:00:00Z","cards":[]}`), &legacy))
	assertEqual(t, legacy.PhaseCounts, map[Phase]int(nil))
}

func TestOverviewPhaseCountsUnavailableLeaveBoardUsable(t *testing.T) {
	local, db := backendFixture(t)
	owner := createProject(t, local, projectID(44)).ID
	first := createTask(t, local, owner)
	second := createTask(t, local, owner)
	after := min(first.ID, second.ID)
	// The board range starts after the damaged record, but the whole-project
	// count must read it. Counts are then omitted rather than guessed.
	replaceEligibilityRow(t, db, taskNamespace(owner), string(after), []byte("{}"))
	q := OverviewRequest{ProjectID: owner, Phase: PhaseBacklog, After: after}
	s, err := local.Overview(t.Context(), q)
	require(t, err)
	assertEqual(t, len(s.Cards), 1)
	assertEqual(t, s.PhaseCounts, map[Phase]int(nil))
	assertEqual(t, s.Matches(q), true)

	replaceEligibilityRow(t, db, taskNamespace(owner), string(after), nil)
	require(t, db.ReadRecords(func(view store.RecordView) error {
		assertEqual(t, overviewCountsForFlow(t.Context(), view, owner, 2, flow.Default().Names()), allPhaseCounts(1, 0, 0, 0, 0, 0))
		// Projects above the scan bound have no published count.
		assertEqual(t, overviewCountsForFlow(t.Context(), view, owner, 0, flow.Default().Names()), map[Phase]int(nil))
		canceled, cancel := context.WithCancel(t.Context())
		cancel()
		assertEqual(t, overviewCountsForFlow(canceled, view, owner, 2, flow.Default().Names()), map[Phase]int(nil))
		return nil
	}))

}

func TestOverviewSnapshotRejectsMalformedPhaseCounts(t *testing.T) {
	q := OverviewRequest{ProjectID: projectID(1), Phase: PhaseShip}
	valid := OverviewSnapshot{OverviewRequest: q, Name: "Fixture", At: fixtureTime,
		Cards:       []OverviewCard{{TaskID: taskID(1), Title: "Card", Revision: 1, Status: StatusComplete}},
		PhaseCounts: allPhaseCounts(1, 0, 0, 0, 2, 1), FlowPhases: flow.Default().Names()}
	assertEqual(t, valid.Matches(q), true)
	for name, counts := range map[string]map[Phase]int{
		"missing phase":             {PhaseBacklog: 0, PhaseShaping: 0, PhaseBuild: 0, PhaseQA: 0, PhaseShip: 2},
		"unknown phase":             {PhaseBacklog: 0, PhaseShaping: 0, PhaseBuild: 0, PhaseQA: 0, PhaseShip: 2, "bogus": 1},
		"extra phase":               {PhaseBacklog: 0, PhaseShaping: 0, PhaseBuild: 0, PhaseQA: 0, PhaseShip: 2, PhaseTAD: 0, "bogus": 1},
		"negative":                  allPhaseCounts(-1, 0, 0, 0, 2, 0),
		"above bound":               allPhaseCounts(0, 0, 0, 0, overviewCountLimit+1, 0),
		"tasks above bound":         allPhaseCounts(overviewCountLimit, 0, 0, 0, 1, 0),
		"phase count exceeds total": {"overview": 1, PhaseBacklog: 0, PhaseShaping: 0, PhaseBuild: 0, PhaseQA: 0, PhaseShip: 1, PhaseTAD: 2},
		"fewer than page":           allPhaseCounts(0, 0, 0, 0, 0, 0),
	} {
		s := valid
		s.PhaseCounts = counts
		if s.Matches(q) {
			t.Fatalf("%s counts accepted: %+v", name, counts)
		}
	}
}

func TestOverviewCountRejectsUnreadableNamespace(t *testing.T) {
	_, db := backendFixture(t)
	require(t, db.ReadRecords(func(view store.RecordView) error {
		owner := project.ID(strings.Repeat("x", 40000))
		assertEqual(t, overviewCountsForFlow(t.Context(), view, owner, 1, flow.Default().Names()), map[Phase]int(nil))
		return nil
	}))
}

func TestOverviewOpenInboxCountsUnresolvedEntries(t *testing.T) {
	local, _ := backendFixture(t)
	owner := createProject(t, local, projectID(45)).ID
	task := createTask(t, local, owner)
	q := OverviewRequest{ProjectID: owner, Phase: PhaseBacklog}
	read := func() OverviewSnapshot {
		t.Helper()
		s, err := local.Overview(t.Context(), q)
		require(t, err)
		if !s.Matches(q) {
			t.Fatalf("snapshot with inbox count rejected: %+v", s)
		}
		return s
	}
	none := 0
	s := read()
	assertEqual(t, s.OpenInbox, &none)
	assertEqual(t, len(s.Cards), 1)
	// The card carries the task's own update time, read with the card.
	if !s.Cards[0].UpdatedAt.Equal(task.UpdatedAt) || s.Cards[0].UpdatedAt.IsZero() {
		t.Fatalf("card updated_at %v, task %v", s.Cards[0].UpdatedAt, task.UpdatedAt)
	}

	// Read entries stay open; a resolved entry does not count.
	draft := newInboxDraft()
	createInbox(t, local, owner, draft)
	acknowledged := createInbox(t, local, owner, draft)
	resolved := createInbox(t, local, owner, draft)
	_, err := local.AcknowledgeInboxEntry(owner, acknowledged.ID, 1, "reader")
	require(t, err)
	_, err = local.ResolveInboxEntry(owner, resolved.ID, 1, InboxResolutionInput{Actor: "reviewer", Disposition: InboxAcknowledged})
	require(t, err)
	two := 2
	assertEqual(t, read().OpenInbox, &two)

	// Both fields are part of the explicit reply contract, and an older
	// daemon's reply leaves them absent.
	raw, err := json.Marshal(OverviewSnapshot{OpenInbox: &two, Cards: []OverviewCard{{UpdatedAt: fixtureTime}}})
	require(t, err)
	for _, want := range []string{`"open_inbox":2`, `"updated_at":"2026-01-02T03:04:05.000000006Z"`} {
		if !strings.Contains(string(raw), want) {
			t.Fatalf("reply lacks %s: %s", want, raw)
		}
	}
	var legacy OverviewSnapshot
	require(t, json.Unmarshal([]byte(`{"project_id":"","phase":"","after":"","project_name":"x","as_of":"2026-01-01T00:00:00Z","cards":[{"task_id":"","revision":1,"title":"Card","status":"queued"}]}`), &legacy))
	assertEqual(t, legacy.OpenInbox, (*int)(nil))
	assertEqual(t, legacy.Cards[0].UpdatedAt.IsZero(), true)

	// A client rejects a count outside the daemon's own bound.
	for _, count := range []int{-1, overviewCountLimit + 1} {
		bad := s
		bad.OpenInbox = &count
		if bad.Matches(q) {
			t.Fatalf("open inbox count %d accepted", count)
		}
	}
}

func TestOverviewOpenInboxUnavailableLeavesBoardUsable(t *testing.T) {
	local, db := backendFixture(t)
	owner := createProject(t, local, projectID(46)).ID
	createTask(t, local, owner)
	draft := newInboxDraft()
	damaged := createInbox(t, local, owner, draft)
	createInbox(t, local, owner, draft)
	// A damaged entry leaves the count unknown rather than guessed, and the
	// board keeps its cards.
	replaceEligibilityRow(t, db, inboxNamespace(owner), string(damaged.ID), []byte("{}"))
	q := OverviewRequest{ProjectID: owner, Phase: PhaseBacklog}
	s, err := local.Overview(t.Context(), q)
	require(t, err)
	assertEqual(t, len(s.Cards), 1)
	assertEqual(t, s.OpenInbox, (*int)(nil))
	assertEqual(t, s.Matches(q), true)

	replaceEligibilityRow(t, db, inboxNamespace(owner), string(damaged.ID), nil)
	require(t, db.ReadRecords(func(view store.RecordView) error {
		one := 1
		assertEqual(t, overviewOpenInbox(t.Context(), view, owner, 1), &one)
		// Projects above the scan bound have no published count.
		assertEqual(t, overviewOpenInbox(t.Context(), view, owner, 0), (*int)(nil))
		canceled, cancel := context.WithCancel(t.Context())
		cancel()
		assertEqual(t, overviewOpenInbox(canceled, view, owner, 1), (*int)(nil))
		unreadable := project.ID(strings.Repeat("x", 40000))
		assertEqual(t, overviewOpenInbox(t.Context(), view, unreadable, 1), (*int)(nil))
		return nil
	}))
}
