package tracking

import (
	"context"
	json "encoding/json/v2"
	"strings"
	"testing"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
)

func allPhaseCounts(backlog, shaping, build, qa, ship, tad int) map[Phase]int {
	return map[Phase]int{PhaseBacklog: backlog, PhaseShaping: shaping, PhaseBuild: build, PhaseQA: qa, PhaseShip: ship, PhaseTAD: tad}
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
		damageDeliveryFixture(t, db, taskNamespace(owner.ID), string(task.ID), tadRaw(t, task))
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
	damageDeliveryFixture(t, db, taskNamespace(owner), string(after), []byte("{}"))
	q := OverviewRequest{ProjectID: owner, Phase: PhaseBacklog, After: after}
	s, err := local.Overview(t.Context(), q)
	require(t, err)
	assertEqual(t, len(s.Cards), 1)
	assertEqual(t, s.PhaseCounts, map[Phase]int(nil))
	assertEqual(t, s.Matches(q), true)

	damageDeliveryFixture(t, db, taskNamespace(owner), string(after), nil)
	require(t, db.ReadRecords(func(view store.RecordView) error {
		assertEqual(t, overviewCounts(t.Context(), view, owner, 2), allPhaseCounts(1, 0, 0, 0, 0, 0))
		// Projects above the scan bound have no published count.
		assertEqual(t, overviewCounts(t.Context(), view, owner, 0), map[Phase]int(nil))
		canceled, cancel := context.WithCancel(t.Context())
		cancel()
		assertEqual(t, overviewCounts(canceled, view, owner, 2), map[Phase]int(nil))
		return nil
	}))
	damageDeliveryFixture(t, db, relationshipNamespace, string(owner), []byte("{}"))
	require(t, db.ReadRecords(func(view store.RecordView) error {
		assertEqual(t, overviewCounts(t.Context(), view, owner, 2), map[Phase]int(nil))
		return nil
	}))
}

func TestOverviewSnapshotRejectsMalformedPhaseCounts(t *testing.T) {
	q := OverviewRequest{ProjectID: projectID(1), Phase: PhaseShip}
	valid := OverviewSnapshot{OverviewRequest: q, Name: "Fixture", At: fixtureTime,
		Cards:       []OverviewCard{{TaskID: taskID(1), Title: "Card", Revision: 1, Status: StatusComplete}},
		PhaseCounts: allPhaseCounts(1, 0, 0, 0, 2, 1)}
	assertEqual(t, valid.Matches(q), true)
	for name, counts := range map[string]map[Phase]int{
		"missing phase":               {PhaseBacklog: 0, PhaseShaping: 0, PhaseBuild: 0, PhaseQA: 0, PhaseShip: 2},
		"unknown phase":               {PhaseBacklog: 0, PhaseShaping: 0, PhaseBuild: 0, PhaseQA: 0, PhaseShip: 2, "bogus": 1},
		"extra phase":                 {PhaseBacklog: 0, PhaseShaping: 0, PhaseBuild: 0, PhaseQA: 0, PhaseShip: 2, PhaseTAD: 0, "bogus": 1},
		"negative":                    allPhaseCounts(-1, 0, 0, 0, 2, 0),
		"above bound":                 allPhaseCounts(0, 0, 0, 0, overviewCountLimit+1, 0),
		"tasks above bound":           allPhaseCounts(overviewCountLimit, 0, 0, 0, 1, 0),
		"monitoring without delivery": allPhaseCounts(0, 0, 0, 0, 1, 2),
		"fewer than page":             allPhaseCounts(0, 0, 0, 0, 0, 0),
	} {
		s := valid
		s.PhaseCounts = counts
		if s.Matches(q) {
			t.Fatalf("%s counts accepted: %+v", name, counts)
		}
	}
}

func TestOverviewPhaseCountsFailClosedOnUnreadableEvidence(t *testing.T) {
	f := newTADFixture(t)
	owner, id := f.task.ProjectID, f.task.ID
	count := func(owner project.ID) map[Phase]int {
		t.Helper()
		var counts map[Phase]int
		require(t, f.db.ReadRecords(func(view store.RecordView) error {
			counts = overviewCounts(t.Context(), view, owner, overviewCountLimit)
			return nil
		}))
		return counts
	}
	assertEqual(t, count(owner), allPhaseCounts(0, 0, 0, 0, 1, 1))
	// Damaged delivery evidence of any task withholds every count.
	key := buildIndexKey(owner, id)
	raw, err := f.db.Get(deliveryLatest, key)
	require(t, err)
	damageDeliveryFixture(t, f.db, deliveryLatest, key, []byte("{}"))
	assertEqual(t, count(owner), map[Phase]int(nil))
	damageDeliveryFixture(t, f.db, deliveryLatest, key, raw)
	// A task namespace beyond the store key bound cannot be scanned.
	assertEqual(t, count(project.ID(strings.Repeat("x", 32760))), map[Phase]int(nil))
}
