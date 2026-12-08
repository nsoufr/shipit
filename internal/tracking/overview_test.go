package tracking

import (
	"context"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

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
		damageDeliveryFixture(t, db, taskNamespace(owner.ID), string(task.ID), tadRaw(t, task))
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

	damageDeliveryFixture(t, db, metricCheckpoint, "source", []byte("invalid"))
	unavailable := read(q)
	assertEqual(t, unavailable.Metrics, (*MetricsReport)(nil))
	assertEqual(t, len(unavailable.Cards), 1)

	damageDeliveryFixture(t, db, relationshipNamespace, string(owner.ID), []byte("{}"))
	_, err = local.Overview(t.Context(), q)
	assertError(t, err, store.ErrCorrupt)
	damageDeliveryFixture(t, db, relationshipNamespace, string(owner.ID), nil)
	damageDeliveryFixture(t, db, taskNamespace(owner.ID), string(taskID(overviewPageSize+1)), []byte("{}"))
	_, err = local.Overview(t.Context(), q)
	assertError(t, err, store.ErrCorrupt)
	damageDeliveryFixture(t, db, taskNamespace(owner.ID), string(taskID(overviewPageSize+1)), nil)
	damageDeliveryFixture(t, db, splitNamespace(owner.ID), string(taskID(1)), []byte("{}"))
	q.After = ""
	_, err = local.Overview(t.Context(), q)
	assertError(t, err, store.ErrCorrupt)
}

func TestOverviewIndependentDeliveryAndMonitoring(t *testing.T) {
	f := newTADFixture(t)
	f.task = advance(t, f.local, f.task, StartQA, f.task.PR)
	f.task = advance(t, f.local, f.task, ReportQAPass, f.task.PR)
	owner, id := f.task.ProjectID, f.task.ID
	read := func(phase Phase) OverviewSnapshot {
		t.Helper()
		s, err := f.local.Overview(t.Context(), OverviewRequest{ProjectID: owner, Phase: phase})
		require(t, err)
		return s
	}
	ship := read(PhaseShip)
	assertEqual(t, len(ship.Cards), 1)
	assertEqual(t, ship.Cards[0].Status, StatusComplete)
	assertEqual(t, ship.Cards[0].Summary, "Delivered")
	mon := read(PhaseTAD)
	assertEqual(t, len(mon.Cards), 1)
	assertEqual(t, mon.Cards[0].TaskID, id)
	assertEqual(t, mon.Cards[0].Status, StatusWaitingForUser)
	_, err := f.decide(1, TADDecisionInput{Action: TADSkip, Actor: "Fixture operator", Revision: f.schedule.Jobs[0].Revision})
	require(t, err)
	skipped := read(PhaseTAD)
	if !skipped.Cards[0].Attention || !strings.Contains(skipped.Cards[0].Summary, "1 skipped") {
		t.Fatalf("skipped window not disclosed: %+v", skipped)
	}
	if !strings.Contains(mon.Cards[0].Summary, "next intent ") {
		t.Fatalf("missing future monitoring window: %+v", mon.Cards[0])
	}
	assertEqual(t, ship.Metrics.Implementation.Delivered, mon.Metrics.Implementation.Delivered)
	assertEqual(t, ship.Metrics.Deployments, mon.Metrics.Deployments)
	after, err := f.local.GetTask(owner, id)
	require(t, err)
	assertEqual(t, after.Status, StatusWaitingForUser)
	assertEqual(t, after.Revision, f.task.Revision)

	activeKey := buildIndexKey(owner, id)
	damageDeliveryFixture(t, f.db, tadActive, activeKey, nil)
	assertEqual(t, len(read(PhaseTAD).Cards), 0)
	damageDeliveryFixture(t, f.db, tadActive, activeKey, []byte("bad"))
	_, err = f.local.Overview(t.Context(), OverviewRequest{ProjectID: owner, Phase: PhaseTAD})
	assertError(t, err, store.ErrCorrupt)
	damageDeliveryFixture(t, f.db, tadActive, activeKey, []byte(f.schedule.ID))
	f.input.Environment = "unconfirmed staging"
	_, err = f.publish()
	require(t, err)
	blocked := read(PhaseTAD).Cards[0]
	assertEqual(t, blocked.Status, StatusBlocked)
	if !blocked.Attention || !strings.Contains(blocked.Summary, "setup incomplete") {
		t.Fatalf("monitoring setup gap concealed: %+v", blocked)
	}
}

func TestOverviewMonitoringOutcomeIsIndependentOfNextWindow(t *testing.T) {
	f := newTADFixture(t)
	schedule, route := readyTADFixture(t, f)
	owner, id := f.task.ProjectID, f.task.ID
	ledger := f.local.Reservations(reservationSettings(t, ""))
	a, err := ledger.BeginTAD(owner, id, schedule.ID, 1, route)
	require(t, err)
	read := func() OverviewCard {
		t.Helper()
		s, err := f.local.Overview(t.Context(), OverviewRequest{ProjectID: owner, Phase: PhaseTAD})
		require(t, err)
		assertEqual(t, len(s.Cards), 1)
		return s.Cards[0]
	}
	assertEqual(t, read().Status, StatusQueued)
	bundle := tadRunResources(t, f, schedule, a, schedule.Subject.MergedRevision)
	_, grant, err := f.local.RecordHarnessLaunch(owner, a.RunID, 1, bundle.Revision, "codex", nil)
	require(t, err)
	assertEqual(t, read().Status, StatusRunning)
	_, err = f.local.FinishHarnessExecution(grant, HarnessCompletion{Outcome: HarnessStartFailed})
	require(t, err)
	require(t, f.local.FinishTAD(owner, a.RunID, "Synthetic launch failed.", nil))
	failed := read()
	assertEqual(t, failed.Status, StatusQueued)
	if !strings.Contains(failed.Summary, "inconclusive") || !strings.Contains(failed.Summary, "1 failed/incomplete") {
		t.Fatalf("next window concealed prior failure: %+v", failed)
	}
	active, err := f.inspect()
	require(t, err)
	a = active.Attempts[0]
	for _, tc := range []struct {
		out    TADOutcome
		status Status
	}{
		{TADPassed, StatusComplete}, {TADUncertain, StatusBlocked}, {TADPartial, StatusFailed},
	} {
		a.Outcome = tc.out
		damageDeliveryFixture(t, f.db, tadAttempts(owner), string(a.RunID), tadRaw(t, a))
		status, _, err := overviewWindow(f.db, *active.Schedule, 0, active.Schedule.Jobs[0])
		require(t, err)
		assertEqual(t, status, tc.status)
	}
	a.IntentAt = a.IntentAt.Add(time.Second)
	damageDeliveryFixture(t, f.db, tadAttempts(owner), string(a.RunID), tadRaw(t, a))
	_, err = f.local.Overview(t.Context(), OverviewRequest{ProjectID: owner, Phase: PhaseTAD})
	assertError(t, err, store.ErrCorrupt)

	skipped, _, err := overviewWindow(f.db, TADSchedule{}, 0, TADJob{State: TADSkipped})
	require(t, err)
	assertEqual(t, skipped, StatusComplete)
}

func TestOverviewSnapshotRejectsWrongScopeOrUnusableData(t *testing.T) {
	q := OverviewRequest{ProjectID: projectID(1), Phase: PhaseBacklog}
	at := fixtureTime
	end := at.Truncate(time.Minute)
	valid := OverviewSnapshot{OverviewRequest: q, Name: "Fixture", At: at, Cards: []OverviewCard{{TaskID: taskID(1), Title: "Card", Revision: 1, Status: StatusQueued}}, Next: taskID(2)}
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
	damageDeliveryFixture(t, db, taskNamespace(owner), string(task.ID), tadRaw(t, task))
	s, err := local.Overview(t.Context(), q)
	assertError(t, err, ErrOverviewLimit)
	assertEqual(t, s, OverviewSnapshot{})

	err = db.ReadRecords(func(view store.RecordView) error {
		s := OverviewSnapshot{OverviewRequest: OverviewRequest{ProjectID: owner, Phase: PhaseBacklog, After: TaskID(strings.Repeat("x", 40000))}}
		return readOverview(t.Context(), view, &s)
	})
	assertError(t, err, store.ErrInvalid)
}

func TestOverviewMonitoringExcludesSupersededAndRejectsBrokenProvenance(t *testing.T) {
	f := newTADFixture(t)
	owner, id := f.task.ProjectID, f.task.ID
	q := OverviewRequest{ProjectID: owner, Phase: PhaseTAD}
	key := buildIndexKey(owner, id)
	raw, err := f.db.Get(deliveryLatest, key)
	require(t, err)
	damageDeliveryFixture(t, f.db, deliveryLatest, key, []byte("{}"))
	_, err = f.local.Overview(t.Context(), q)
	assertError(t, err, store.ErrCorrupt)
	damageDeliveryFixture(t, f.db, deliveryLatest, key, raw)
	head, err := f.db.Get(tadPlanHeads, key)
	require(t, err)
	damageDeliveryFixture(t, f.db, tadPlanHeads, key, []byte("{}"))
	_, err = f.local.Overview(t.Context(), q)
	assertError(t, err, store.ErrCorrupt)
	damageDeliveryFixture(t, f.db, tadPlanHeads, key, head)
	decisionKey := versionKey(f.input.Source.ReleaseDecision)
	decisionNamespace := decisionNamespace(owner, id)
	decision, err := f.db.Get(decisionNamespace, decisionKey)
	require(t, err)
	damageDeliveryFixture(t, f.db, decisionNamespace, decisionKey, []byte("{}"))
	_, err = f.local.Overview(t.Context(), q)
	assertError(t, err, store.ErrCorrupt)
	damageDeliveryFixture(t, f.db, decisionNamespace, decisionKey, nil)
	_, err = f.local.Overview(t.Context(), q)
	assertError(t, err, store.ErrCorrupt)
	damageDeliveryFixture(t, f.db, decisionNamespace, decisionKey, decision)

	s := f.schedule
	s.Jobs = append([]TADJob{}, s.Jobs...)
	for i := range s.Jobs {
		s.Jobs[i].State, s.Jobs[i].Notice = TADSuperseded, ""
	}
	damageDeliveryFixture(t, f.db, tadSchedules(owner, id), s.ID, tadRaw(t, s))
	createTask(t, f.local, owner)
	report, err := f.local.Overview(t.Context(), q)
	require(t, err)
	assertEqual(t, len(report.Cards), 0)
}
