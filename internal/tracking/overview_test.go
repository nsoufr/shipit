package tracking

import (
	"context"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/contribyard/shipit/internal/flow"
	"github.com/contribyard/shipit/internal/store"
)

func TestOverviewSparsePageAndBoardErrors(t *testing.T) {
	local, db := backendFixture(t)
	owner := createProject(t, local, projectID(41))
	now := fixtureTime
	// Stable IDs make a sparse first phase range reproducible.
	for i := 1; i <= overviewPageSize+1; i++ {
		task := Task{ID: taskID(i), ProjectID: owner.ID, Title: strings.Repeat("界", 400), Revision: 1,
			Priority: P4, CreatedAt: now, UpdatedAt: now, Phase: PhaseBacklog, Status: StatusQueued}
		if i == overviewPageSize+1 {
			task.Phase = PhaseShaping
		}
		replaceEligibilityRow(t, db, taskNamespace(owner.ID), string(task.ID), fixtureJSON(t, task))
	}
	q := OverviewRequest{ProjectID: owner.ID, Phase: PhaseShaping}
	read := func(q OverviewRequest) OverviewSnapshot {
		t.Helper()
		result, err := local.Overview(t.Context(), q)
		require(t, err)
		if !result.Matches(q) {
			t.Fatalf("unexpected board reply: %+v", result)
		}
		return result
	}
	first := read(q)
	assertEqual(t, len(first.Cards), 0)
	assertEqual(t, first.Next, taskID(overviewPageSize))
	q.After = first.Next
	last := read(q)
	assertEqual(t, len(last.Cards), 1)
	assertEqual(t, last.Next, "")
	assertEqual(t, last.Cards[0].TaskID, taskID(overviewPageSize+1))
	if !utf8.ValidString(last.Cards[0].Title) || len(last.Cards[0].Title) > overviewTitleBytes ||
		!strings.HasSuffix(last.Cards[0].Title, "…") {
		t.Fatalf("unbounded or invalid title %q", last.Cards[0].Title)
	}
	assertEqual(t, last.Metrics.To, now.Truncate(time.Minute))
	assertEqual(t, last.Metrics.To.Sub(last.Metrics.From), 7*24*time.Hour)
	assertEqual(t, last.Metrics.CaughtUp, true)

	_, err := local.Overview(t.Context(), OverviewRequest{ProjectID: "bad", Phase: PhaseBuild})
	assertError(t, err, ErrInvalid)
	_, err = local.Overview(t.Context(), OverviewRequest{ProjectID: projectID(42), Phase: PhaseShip})
	assertError(t, err, ErrNotFound)
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = local.Overview(canceled, q)
	assertError(t, err, context.Canceled)

	replaceEligibilityRow(t, db, metricCheckpoint, "source", []byte("invalid"))
	unavailable := read(q)
	assertEqual(t, unavailable.Metrics, (*MetricsReport)(nil))
	assertEqual(t, len(unavailable.Cards), 1)

	// A board neither validates historical relationships nor projects
	// delivery through them. Its placement is read from the card.
	replaceEligibilityRow(t, db, relationshipNamespace, string(owner.ID), []byte("{}"))
	intact := read(q)
	assertEqual(t, intact.Cards, unavailable.Cards)
	replaceEligibilityRow(t, db, taskNamespace(owner.ID), string(taskID(overviewPageSize+1)), []byte("{}"))
	_, err = local.Overview(t.Context(), q)
	assertError(t, err, store.ErrCorrupt)
	replaceEligibilityRow(t, db, taskNamespace(owner.ID), string(taskID(overviewPageSize+1)), nil)
	replaceEligibilityRow(t, db, splitNamespace(owner.ID), string(taskID(1)), []byte("{}"))
	q.After = ""
	_, err = local.Overview(t.Context(), q)
	assertError(t, err, store.ErrCorrupt)
}

func TestOverviewSnapshotRejectsWrongScopeOrUnusableData(t *testing.T) {
	q := OverviewRequest{ProjectID: projectID(1), Phase: PhaseBacklog}
	at := fixtureTime
	end := at.Truncate(time.Minute)
	valid := OverviewSnapshot{OverviewRequest: q, Name: "Fixture", At: at, Cards: []OverviewCard{{TaskID: taskID(1), Title: "Card", Revision: 1, Status: StatusQueued}}, Next: taskID(2), FlowPhases: flow.Default().Names()}
	assertEqual(t, valid.Matches(q), true)
	for _, mutate := range []func(*OverviewSnapshot){
		func(s *OverviewSnapshot) { s.ProjectID = projectID(2) },
		func(s *OverviewSnapshot) { s.Next = "bad" },
		func(s *OverviewSnapshot) { s.Cards[0].Status = "bad" },
		func(s *OverviewSnapshot) { s.Cards[0].TaskID = taskID(3) },
		func(s *OverviewSnapshot) { s.Cards = nil },
		func(s *OverviewSnapshot) {
			s.Metrics = &MetricsReport{MetricsQuery: MetricsQuery{ProjectID: q.ProjectID, To: end, From: end.Add(-time.Hour)}}
		},
	} {
		s := valid
		s.Cards = append([]OverviewCard{}, valid.Cards...)
		mutate(&s)
		assertEqual(t, s.Matches(q), false)
	}
}

func TestOverviewEvidenceLimitLeavesNoPartialCards(t *testing.T) {
	local, db := backendFixture(t)
	owner := createProject(t, local, projectID(1)).ID
	q := OverviewRequest{ProjectID: owner, Phase: PhaseBacklog}
	task := createTask(t, local, owner)
	task.Description = strings.Repeat("X", 17<<20)
	replaceEligibilityRow(t, db, taskNamespace(owner), string(task.ID), fixtureJSON(t, task))
	s, err := local.Overview(t.Context(), q)
	assertError(t, err, ErrOverviewLimit)
	assertEqual(t, s, OverviewSnapshot{})

	err = db.ReadRecords(func(view store.RecordView) error {
		s := OverviewSnapshot{OverviewRequest: OverviewRequest{ProjectID: owner, Phase: PhaseBacklog, After: TaskID(strings.Repeat("x", 40000))}}
		return readOverview(t.Context(), view, &s, flow.Default())
	})
	assertError(t, err, store.ErrInvalid)
}
