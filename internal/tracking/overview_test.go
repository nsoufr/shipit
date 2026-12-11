package tracking

import (
	"context"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/harness"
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
	assertEqual(t, ship.Metrics.Phases, mon.Metrics.Phases)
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
	// An uncertain launch remains distinct from a confirmed observation.
	a.Outcome = TADUncertain
	damageDeliveryFixture(t, f.db, tadAttempts(owner), string(a.RunID), tadRaw(t, a))
	status, _, err := overviewWindow(f.db, *active.Schedule, *active.Plan, 0, active.Schedule.Jobs[0])
	require(t, err)
	assertEqual(t, status, StatusBlocked)
	a.IntentAt = a.IntentAt.Add(time.Second)
	damageDeliveryFixture(t, f.db, tadAttempts(owner), string(a.RunID), tadRaw(t, a))
	_, err = f.local.Overview(t.Context(), OverviewRequest{ProjectID: owner, Phase: PhaseTAD})
	assertError(t, err, store.ErrCorrupt)

	skipped, _, err := overviewWindow(f.db, TADSchedule{}, TADPlan{}, 0, TADJob{State: TADSkipped})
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
		func(s *OverviewSnapshot) { s.Cards[0].Decisions = []DecisionAction{Stop, "bad"} },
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

func TestOverviewConfirmedDeliveryKeepsCanonicalPositions(t *testing.T) {
	f := newDeliveryFixture(t)
	child, pull := f.task(t, 17)
	owner := child.ProjectID
	parent := createTask(t, f.local, owner)
	require(t, f.local.AttachTask(owner, child.ID, parent.ID))
	f.accept(t, fixtureDeliveryScript, nil)
	run := f.launch(t, child, pull)
	result := f.result()
	require(t, f.local.FinishDelivery(run, true, "", &result))
	placements := make(map[TaskID]OverviewCard)
	for _, phase := range []Phase{PhaseBacklog, PhaseShaping, PhaseBuild, PhaseQA, PhaseShip} {
		s, err := f.local.Overview(t.Context(), OverviewRequest{ProjectID: owner, Phase: phase})
		require(t, err)
		// Both canonical positions differ from the single displayed placement.
		assertEqual(t, s.PhaseCounts, allPhaseCounts(0, 0, 0, 0, 2, 0))
		for _, card := range s.Cards {
			assertEqual(t, phase, PhaseShip)
			assertEqual(t, placements[card.TaskID], OverviewCard{})
			placements[card.TaskID] = card
			assertEqual(t, card.Status, StatusComplete)
		}
	}
	assertEqual(t, len(placements), 2)
	assertEqual(t, placements[child.ID].Summary, "Delivered · external PR")
	assertEqual(t, placements[parent.ID].Summary, "Delivered · aggregate")
	leaf, err := f.local.GetTask(owner, child.ID)
	require(t, err)
	assertEqual(t, leaf.Phase, PhaseQA)
	assertEqual(t, leaf.Status, StatusQueued)
	assertEqual(t, leaf.Delivery.Aggregate, false)
	aggregate, err := f.local.GetTask(owner, parent.ID)
	require(t, err)
	assertEqual(t, aggregate.Phase, PhaseBacklog)
	assertEqual(t, aggregate.Status, StatusQueued)
	assertEqual(t, aggregate.Delivery.Aggregate, true)

	// No plan has been published, so a version-zero schedule with no head is valid.
	require(t, f.local.ReconcileTAD(t.Context(), time.Time{}, config.Config{}))
	view, err := f.local.InspectTAD(owner, child.ID, "")
	require(t, err)
	assertEqual(t, view.Schedule.PlanVersion, uint64(0))
	s, err := f.local.Overview(t.Context(), OverviewRequest{ProjectID: owner, Phase: PhaseTAD})
	require(t, err)
	assertEqual(t, len(s.Cards), 1)
	assertEqual(t, s.Cards[0].TaskID, child.ID)
	assertEqual(t, s.Cards[0].Attention, true)
	// Only the confirmed leaf delivery gains an independent monitoring card.
	assertEqual(t, s.PhaseCounts, allPhaseCounts(0, 0, 0, 0, 2, 1))
	assertEqual(t, s.Matches(OverviewRequest{ProjectID: owner, Phase: PhaseTAD}), true)
}

func TestOverviewMonitoringReportsExistingExecutionGap(t *testing.T) {
	f := newTADFixture(t)
	for _, window := range []int{1, 2} {
		_, err := f.decide(window, TADDecisionInput{Action: TADRun, Actor: "Fixture reviewer", Revision: f.schedule.Jobs[window-1].Revision})
		require(t, err)
	}
	view, err := f.inspect()
	require(t, err)
	q := OverviewRequest{ProjectID: f.task.ProjectID, Phase: PhaseTAD}
	s, err := f.local.Overview(t.Context(), q)
	require(t, err)
	assertEqual(t, len(s.Cards), 1)
	card := s.Cards[0]
	assertEqual(t, card.Status, StatusBlocked)
	assertEqual(t, card.Attention, true)
	if view.ExecutionGap == "" || !strings.Contains(card.Summary, view.ExecutionGap) || !strings.Contains(card.Summary, "next intent") {
		t.Fatalf("monitoring card omitted execution gap or intent: %+v", card)
	}
	after, err := f.inspect()
	require(t, err)
	assertEqual(t, after.Schedule.Jobs[0], view.Schedule.Jobs[0])
	assertEqual(t, after.Schedule.Jobs[1], view.Schedule.Jobs[1])

	key := buildIndexKey(q.ProjectID, f.task.ID)
	damageDeliveryFixture(t, f.db, tadPlanHeads, key, nil)
	s, err = f.local.Overview(t.Context(), q)
	assertError(t, err, store.ErrCorrupt)
	assertEqual(t, s, OverviewSnapshot{})

	damageDeliveryFixture(t, f.db, tadPlanHeads, key, tadRaw(t, f.plan.Version))
	f.input.Instructions = "Use the updated dashboard monitoring instructions"
	newPlan, err := f.publish()
	require(t, err)
	assertEqual(t, newPlan.Version, f.plan.Version+1)
	damageDeliveryFixture(t, f.db, tadActive, key, []byte(f.schedule.ID))
	s, err = f.local.Overview(t.Context(), q)
	require(t, err)
	assertEqual(t, len(s.Cards), 0)
}

func TestOverviewMonitoringRequiresObservedPass(t *testing.T) {
	f := newTADFixture(t)
	schedule, route := readyTADFixture(t, f)
	owner, id := f.task.ProjectID, f.task.ID
	ledger := f.local.Reservations(reservationSettings(t, ""))
	q := OverviewRequest{ProjectID: owner, Phase: PhaseTAD}

	first, err := ledger.BeginTAD(owner, id, schedule.ID, 1, route)
	require(t, err)
	require(t, f.local.FinishTAD(owner, first.RunID, "Cancelled before launch.", nil))
	first, err = readTADAttempt(f.db, owner, first.RunID)
	require(t, err)
	assertEqual(t, first.Outcome, TADInconclusive)
	tampered := first
	tampered.Outcome = TADPassed
	damageDeliveryFixture(t, f.db, tadAttempts(owner), string(first.RunID), tadRaw(t, tampered))
	_, err = f.local.Overview(t.Context(), q)
	assertError(t, err, store.ErrCorrupt)
	damageDeliveryFixture(t, f.db, tadAttempts(owner), string(first.RunID), tadRaw(t, first))

	finish := func(window int, value string) TADAttempt {
		t.Helper()
		second, err := ledger.BeginTAD(owner, id, schedule.ID, window, route)
		require(t, err)
		bundle := tadRunResources(t, f, schedule, second, schedule.Subject.MergedRevision)
		run, grant, err := f.local.RecordHarnessLaunch(owner, second.RunID, 1, bundle.Revision, "codex", nil)
		require(t, err)
		stdout, err := f.artifacts.CreateArtifact(owner, id, ArtifactDraft{Title: "Harness stdout",
			Provenance: Provenance{Source: SourceHarness, Author: run.HarnessAdapter, Reference: string(run.ID)}},
			strings.NewReader("Synthetic tool observation: "+value))
		require(t, err)
		exit := 0
		_, err = f.local.FinishHarnessExecution(grant, HarnessCompletion{Outcome: HarnessSucceeded, ExitCode: &exit,
			Result: &harness.Result{Status: harness.ResultSuccess}, Observations: []harness.EventKind{harness.EventResult},
			Stdout: HarnessOutput{Artifact: &stdout}, Stderr: HarnessOutput{Unavailable: true}})
		require(t, err)
		require(t, f.local.FinishTAD(owner, second.RunID, "", []TADObservation{{Check: fixtureTADCheck.ID, ToolID: "synthetic",
			Reading: &TADReading{Deployment: schedule.DeploymentID, Revision: schedule.Subject.MergedRevision,
				Environment: f.input.Environment, Service: fixtureTADCheck.Service, Value: value}}}))
		recorded, err := readTADAttempt(f.db, owner, second.RunID)
		require(t, err)
		return recorded
	}
	pass := finish(2, fixtureTADCheck.Expected)
	s, err := f.local.Overview(t.Context(), q)
	require(t, err)
	assertEqual(t, len(s.Cards), 1)
	if !strings.Contains(s.Cards[0].Summary, "latest passed") {
		t.Fatalf("verified observation missing from overview: %+v", s.Cards[0])
	}

	originalReading := pass.Readings[0]
	pass.Readings[0].Outcome = TADInconclusive
	damageDeliveryFixture(t, f.db, tadAttempts(owner), string(pass.RunID), tadRaw(t, pass))
	_, err = f.local.Overview(t.Context(), q)
	assertError(t, err, store.ErrCorrupt)
	pass.Readings[0] = originalReading
	pass.Readings[0].Reading.Deployment = "wrong-deployment"
	damageDeliveryFixture(t, f.db, tadAttempts(owner), string(pass.RunID), tadRaw(t, pass))
	_, err = f.local.Overview(t.Context(), q)
	assertError(t, err, store.ErrCorrupt)
	pass.Readings[0].Reading.Deployment = schedule.DeploymentID
	pass.Readings[0].Reading.Value = "Unexpected observation"
	damageDeliveryFixture(t, f.db, tadAttempts(owner), string(pass.RunID), tadRaw(t, pass))
	_, err = f.local.Overview(t.Context(), q)
	assertError(t, err, store.ErrCorrupt)
	pass.Readings[0].Reading.Value = fixtureTADCheck.Expected
	damageDeliveryFixture(t, f.db, tadAttempts(owner), string(pass.RunID), tadRaw(t, pass))

	*f.now = schedule.Jobs[2].Intent
	defect := finish(3, fixtureTADCheck.Defect)
	assertEqual(t, defect.Outcome, TADDefect)
	s, err = f.local.Overview(t.Context(), q)
	require(t, err)
	if s.Cards[0].Status != StatusFailed || !strings.Contains(s.Cards[0].Summary, "latest "+string(TADDefect)) {
		t.Fatalf("verified defect missing from overview: %+v", s.Cards[0])
	}
	originalDefect := defect.Readings[0].DefectTask
	defect.Readings[0].DefectTask = taskID(999)
	damageDeliveryFixture(t, f.db, tadAttempts(owner), string(defect.RunID), tadRaw(t, defect))
	_, err = f.local.Overview(t.Context(), q)
	assertError(t, err, store.ErrCorrupt)
	defect.Readings[0].DefectTask = originalDefect
	defect.Outcome = TADPassed
	damageDeliveryFixture(t, f.db, tadAttempts(owner), string(defect.RunID), tadRaw(t, defect))
	_, err = f.local.Overview(t.Context(), q)
	assertError(t, err, store.ErrCorrupt)
}

func TestOverviewMonitoringFailsClosedOnDeploymentEvidenceRead(t *testing.T) {
	f := newTADFixture(t)
	owner, id := f.task.ProjectID, f.task.ID
	task, err := f.local.GetTask(owner, id)
	require(t, err)
	var reads int
	err = f.db.ReadRecords(func(view store.RecordView) error {
		read := deliveryGetter(func(namespace, key string) ([]byte, error) {
			if namespace == deploymentFacts {
				reads++
				if reads == 2 {
					return nil, ErrOverviewLimit
				}
			}
			return view.Get(namespace, key)
		})
		card, err := overviewMonitoring(read, task, task.Delivery, OverviewCard{})
		assertEqual(t, card, OverviewCard{})
		return err
	})
	assertError(t, err, ErrOverviewLimit)
}
