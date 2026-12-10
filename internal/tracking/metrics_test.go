package tracking

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/store"
)

func TestMetricsFlowClipsRepeatedPhasesAndWaits(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.db")
	db := openFixture(t, path)
	now := fixtureTime
	local := NewLocal(db, func() time.Time { return now })
	owner := projectID(1)
	createProject(t, local, owner)
	task := createTask(t, local, owner)
	step := func(hour int, action WorkflowStep) {
		t.Helper()
		now = fixtureTime.Add(time.Duration(hour) * time.Hour)
		task = advance(t, local, task, action, task.PR)
	}
	choose := func(hour int, action DecisionAction, plan PlanVersion) {
		t.Helper()
		now = fixtureTime.Add(time.Duration(hour) * time.Hour)
		task, _ = decide(t, local, task, action, plan)
	}
	step(1, QueueShaping)
	step(2, StartShaping)
	step(3, AwaitShapingDecision)
	artifacts, err := OpenArtifacts(local, t.TempDir())
	require(t, err)
	plan := planArtifact(t, artifacts, task)
	choose(4, Release, plan)
	step(5, StartBuild)
	step(6, ReportBuildFailure)
	choose(7, Repair, plan)
	step(8, StartBuild)
	choose(9, ReturnToShaping, plan)
	step(10, StartShaping)
	step(11, AwaitShapingDecision)
	choose(12, Stop, PlanVersion{})

	now = fixtureTime.Add(14 * time.Hour)
	query := MetricsQuery{ProjectID: owner, From: fixtureTime.Add(time.Hour), To: fixtureTime.Add(13 * time.Hour)}
	value, err := local.QueryMetrics(t.Context(), query)
	require(t, err)
	flow := value.Implementation
	assertEqual(t, flow.Delivered, uint64(0))
	assertEqual(t, flow.QueueSeconds, 4*3600.0)
	assertEqual(t, flow.UserWaitSeconds, 2*3600.0)
	assertEqual(t, flow.BlockedSeconds, 3600.0)
	assertEqual(t, flow.PhaseSeconds, map[Phase]float64{PhaseShaping: 7 * 3600, PhaseBuild: 5 * 3600})
	assertEqual(t, flow.WIPAtEnd, uint64(0))
	assertEqual(t, flow.WIPTaskSeconds, 11*3600.0)
	assertEqual(t, flow.Rework, map[DecisionAction]uint64{Repair: 1, ReturnToShaping: 1})
	assertEqual(t, value.History.WorkflowGaps, uint64(0))

	query.To = fixtureTime.Add(4 * time.Hour)
	earlier, err := local.QueryMetrics(t.Context(), query)
	require(t, err)
	assertEqual(t, earlier.Implementation.WIPAtEnd, uint64(1))
	assertEqual(t, earlier.Implementation.PhaseSeconds, map[Phase]float64{PhaseShaping: 3 * 3600})
	assertEqual(t, earlier.Implementation.UserWaitSeconds, 3600.0)
	assertEqual(t, earlier.EvidenceWatermark, value.EvidenceWatermark)
}

func TestMetricsSharedDeploymentAndLateActualTime(t *testing.T) {
	f := newDeliveryFixture(t)
	first, firstPull := f.task(t, 17)
	second, secondPull := f.task(t, 18)
	owner := first.ProjectID
	parent := createTask(t, f.local, owner)
	require(t, f.local.AttachTask(owner, first.ID, parent.ID))
	require(t, f.local.AttachTask(owner, second.ID, parent.ID))
	f.accept(t, fixtureDeliveryScript, nil)
	at := func(h int) time.Time { return fixtureTime.Add(time.Duration(h) * time.Hour) }
	*f.now = at(3)
	firstRun := f.launch(t, first, firstPull)
	result := f.result()
	require(t, f.local.FinishDelivery(firstRun, true, "", &result))
	*f.now = at(4)
	window := MetricsQuery{ProjectID: owner, From: at(2), To: at(4)}
	fallback, err := f.local.QueryMetrics(t.Context(), window)
	require(t, err)
	assertEqual(t, fallback.ExternalPRReviews.Delivered, uint64(1))
	assertEqual(t, fallback.ExternalPRReviews.ConfirmationTime, uint64(1))
	assertEqual(t, fallback.ExternalPRReviews.LeadTime, DurationMetrics{Unknown: 1})
	assertEqual(t, fallback.Deployments, DeployMetrics{FirstObserved: 1, ObservedWithoutActual: 1})

	*f.now = at(5)
	secondRun := f.launch(t, second, secondPull)
	result.ActualAt = at(1)
	require(t, f.local.FinishDelivery(secondRun, true, "", &result))
	*f.now = at(6)
	later, err := f.local.QueryMetrics(t.Context(), window)
	require(t, err)
	assertEqual(t, later.ExternalPRReviews.Delivered, uint64(0))
	assertEqual(t, later.Deployments, DeployMetrics{FirstObserved: 1})
	if later.EvidenceWatermark <= fallback.EvidenceWatermark {
		t.Fatalf("late evidence did not advance watermark: %d -> %d", fallback.EvidenceWatermark, later.EvidenceWatermark)
	}
	window.From, window.To = at(1), at(2)
	actual, err := f.local.QueryMetrics(t.Context(), window)
	require(t, err)
	assertEqual(t, actual.ExternalPRReviews.Delivered, uint64(2))
	assertEqual(t, actual.ExternalPRReviews.LeadTime, DurationMetrics{Samples: 2, TotalSeconds: 7200})
	assertEqual(t, actual.Implementation.Delivered, uint64(0))
	assertEqual(t, actual.Deployments, DeployMetrics{Actual: 1})
	window.From, window.To = at(5), at(6)
	agg, err := f.local.QueryMetrics(t.Context(), window)
	require(t, err)
	assertEqual(t, agg.AggregateParents.Delivered, uint64(1))
	assertEqual(t, agg.Implementation.Delivered, uint64(0))
	assertEqual(t, agg.History.LegacyAggregateReceipts, uint64(0))
}

func TestMetricsLagCheckpointResumesAcrossReopenAndConcurrentReads(t *testing.T) {
	path := filepath.Join(t.TempDir(), "metrics.db")
	db := openFixture(t, path)
	now := fixtureTime
	clock := func() time.Time { return now }
	local := NewLocal(db, clock)
	owner := projectID(1)
	createProject(t, local, owner)
	createTask(t, local, owner)
	events := make([]store.NewEvent, metricBatchSize*metricPasses+metricBatchSize+1)
	for i := range events {
		events[i] = store.NewEvent{Namespace: "unrelated", Data: []byte("not a metric")}
	}
	require(t, db.WriteIf(nil, nil, events))
	now = now.Add(time.Hour)
	window := MetricsQuery{ProjectID: owner, From: fixtureTime, To: now}
	lag, err := local.QueryMetrics(t.Context(), window)
	require(t, err)
	assertEqual(t, lag.CaughtUp, false)
	assertEqual(t, lag.MetricsValues, (*MetricsValues)(nil))
	assertEqual(t, lag.EvidenceWatermark, uint64(metricBatchSize*metricPasses))
	assertEqual(t, lag.SourceWatermark, uint64(len(events)+2))
	require(t, db.Close())
	db = openFixture(t, path)
	local = NewLocal(db, clock)
	parallel := make(chan MetricsReport, 4)
	var readers sync.WaitGroup
	for range cap(parallel) {
		readers.Go(func() {
			report, err := local.QueryMetrics(t.Context(), window)
			if err != nil {
				t.Error(err)
			}
			parallel <- report
		})
	}
	readers.Wait()
	close(parallel)
	for result := range parallel {
		if !result.CaughtUp {
			t.Fatalf("restart lost progress: %+v", result)
		}
		assertEqual(t, result.EvidenceWatermark, lag.SourceWatermark)
		assertEqual(t, result.SourceWatermark, lag.SourceWatermark)
		assertEqual(t, result.Implementation.QueueSeconds, 3600.0)
	}
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = local.QueryMetrics(cancelled, window)
	assertError(t, err, context.Canceled)
}

func TestMetricsUnknownWorkflowAndNoFutureWindow(t *testing.T) {
	local, db := backendFixture(t)
	owner := projectID(1)
	createProject(t, local, owner)
	task := createTask(t, local, owner)
	start := task.CreatedAt.Add(-time.Hour)
	window := MetricsQuery{ProjectID: owner, From: start, To: task.CreatedAt.Add(time.Hour)}
	_, err := local.QueryMetrics(t.Context(), window)
	assertError(t, err, ErrInvalid)
	window.To = task.CreatedAt
	empty, err := local.QueryMetrics(t.Context(), window)
	require(t, err)
	assertEqual(t, empty.Implementation.WIPAtEnd, uint64(0))
	assertEqual(t, empty.Implementation.QueueSeconds, 0.0)
	window.ProjectID = projectID(2)
	_, err = local.QueryMetrics(t.Context(), window)
	assertError(t, err, ErrNotFound)
	window.ProjectID = owner
	unpaired := AuditEvent{Kind: "workflow.shaping_started", TaskID: taskID(9), ProjectID: owner,
		At: start, Phase: PhaseShaping, Status: StatusRunning, PreviousPhase: PhaseShaping, PreviousStatus: StatusQueued}
	require(t, commitTracking(db, nil, nil, unpaired))
	report, err := local.QueryMetrics(t.Context(), window)
	require(t, err)
	assertEqual(t, report.History.WorkflowGaps, uint64(1))
	assertEqual(t, report.Implementation.WIPAtEnd, uint64(1))
	assertEqual(t, report.Implementation.WIPTaskSeconds, 3600.0)
}

func TestMetricsTADWindowEligibilityAndSourcePopulation(t *testing.T) {
	local, _ := backendFixture(t)
	owner := projectID(1)
	createProject(t, local, owner)
	task, err := local.CreateExternalReview(owner, NewTask{Title: "Outside review"}, PRRevision{Identity: "p#1", Revision: "head"})
	require(t, err)
	at := func(n int) time.Time { return fixtureTime.Add(time.Duration(n) * time.Second) }
	// Preserve legacy facts with no cancellation timestamp, and model scopes
	// recorded by the native metrics-projection path independently of clocks.
	window := MetricsQuery{ProjectID: owner, From: at(0), To: at(10)}
	replay := metricReplay{MetricsQuery: window, tasks: map[TaskID]*metricTask{task.ID: {external: true, created: at(0)}},
		schedules: map[string]metricSchedule{
			"legacy": {Task: task.ID, Created: at(0), Windows: []metricWindow{
				{Due: at(2), Superseded: true},
				{Due: at(2), Superseded: true, CanceledAt: at(1)},
				{Due: at(2), Superseded: true, CanceledAt: at(2)},
				{Due: at(10)},
			}},
			"setup":          {Task: task.ID, Created: at(1), SetupGap: true, Windows: []metricWindow{{Due: at(3)}}},
			"future":         {Task: task.ID, Created: at(15), Windows: []metricWindow{{Due: at(3)}}},
			"missing-origin": {Task: taskID(3), Created: at(1), Windows: []metricWindow{{Due: at(3)}}},
		},
		attempts: []metricAttempt{
			{Run: "r1", Schedule: "legacy", Window: 1, Finished: at(3), Observed: at(3), Outcome: TADDefect,
				Checks: []metricCheck{{Scope: "exact", Outcome: TADDefect, Defect: taskID(2)}}},
			{Run: "r1", Schedule: "legacy", Window: 1, Finished: at(3), Observed: at(3), Outcome: TADDefect},
			{Run: "r2", Schedule: "legacy", Window: 3, Finished: at(4), Observed: at(4), Outcome: TADHistorical,
				Checks: []metricCheck{{Scope: "exact", Outcome: TADPassed}}},
			{Run: "r3", Schedule: "legacy", Window: 3, Finished: at(5), Observed: at(5), Outcome: TADPassed,
				Checks: []metricCheck{{Scope: "different", Outcome: TADPassed}}},
		}}
	require(t, replay.finishMonitoring(t.Context(), at(12)))
	assertEqual(t, replay.values.Monitoring.Due, uint64(3))
	assertEqual(t, replay.values.ExternalPRReviews.TAD.Due, uint64(2))
	assertEqual(t, replay.values.ExternalPRReviews.TAD.UnknownWindowEligibility, uint64(1))
	assertEqual(t, replay.values.ExternalPRReviews.TAD.SetupGapWindows, uint64(1))
	assertEqual(t, replay.values.ExternalPRReviews.TAD.Results[TADHistorical], uint64(1))
	assertEqual(t, replay.values.UnclassifiedTAD.Due, uint64(1))
	assertEqual(t, replay.values.Monitoring.Covered, uint64(2))
	assertEqual(t, replay.values.ExternalPRReviews.TAD.ProductionDefects, uint64(1))
	assertEqual(t, replay.values.ExternalPRReviews.TAD.VerifiedRecovery, DurationMetrics{Unknown: 1})
	assertEqual(t, replay.values.Implementation.TAD.Due, uint64(0))
	assertEqual(t, replay.values.AggregateParents.TAD.Due, uint64(0))
}

func TestMetricsProjectionFailsAtomicallyOnDamagedEvidence(t *testing.T) {
	for _, namespace := range []string{auditNamespace, deploymentFacts, taskDelivery, aggregateDelivery,
		tadSchedules(projectID(1), taskID(1)), tadAttempts(projectID(1))} {
		t.Run(namespace, func(t *testing.T) {
			local, db := backendFixture(t)
			owner := projectID(1)
			createProject(t, local, owner)
			createTask(t, local, owner)
			require(t, db.WriteIf(nil, nil, []store.NewEvent{{Namespace: namespace, Data: []byte("broken row")}}))
			_, err := local.QueryMetrics(t.Context(), MetricsQuery{ProjectID: owner, From: fixtureTime.Add(-time.Hour), To: fixtureTime})
			assertError(t, err, store.ErrCorrupt)
			require(t, db.ReadRecords(func(view store.RecordView) error {
				checkpoint, err := readMetricCheckpoint(view)
				require(t, err)
				assertEqual(t, checkpoint, uint64(0))
				rows, err := view.Scan(metricNamespace(owner), "", 1)
				require(t, err)
				assertEqual(t, len(rows), 0)
				return nil
			}))
		})
	}
}

func TestMetricsRejectsInvalidCheckpointAndCorruptFact(t *testing.T) {
	for _, fault := range []string{"malformed checkpoint", "future checkpoint", "malformed fact", "invalid receipt"} {
		t.Run(fault, func(t *testing.T) {
			local, db := backendFixture(t)
			owner := projectID(1)
			createProject(t, local, owner)
			task := createTask(t, local, owner)
			window := MetricsQuery{ProjectID: owner, From: fixtureTime.Add(-time.Hour), To: fixtureTime}
			switch fault {
			case "malformed checkpoint":
				damageDeliveryFixture(t, db, metricCheckpoint, "source", []byte("invalid"))
			case "future checkpoint":
				damageDeliveryFixture(t, db, metricCheckpoint, "source", []byte("999999"))
			case "malformed fact":
				_, err := local.QueryMetrics(t.Context(), window)
				require(t, err)
				damageDeliveryFixture(t, db, metricNamespace(owner), versionKey(2), []byte("invalid"))
			case "invalid receipt":
				receipt := deliveryReceipt{Subject: DeliverySubject{Owner: owner, Task: task.ID}, Attempt: "missing-native-attempt", DeploymentID: "rollout", ObservedAt: fixtureTime}
				change, event := deliveryWrite(taskDelivery, buildIndexKey(owner, task.ID), receipt)
				require(t, db.WriteIf(nil, []store.Change{change}, []store.NewEvent{event}))
			}
			_, err := local.QueryMetrics(t.Context(), window)
			assertError(t, err, store.ErrCorrupt)
		})
	}
}

func TestMetricsLegacyAggregateHistoryIsScoped(t *testing.T) {
	local, db := backendFixture(t)
	owner, other := projectID(1), projectID(2)
	createProject(t, local, owner)
	createProject(t, local, other)
	p := createTask(t, local, owner)
	c := createTask(t, local, owner)
	require(t, local.AttachTask(owner, c.ID, p.ID))
	require(t, local.DetachTask(owner, c.ID, p.ID))
	fixture := aggregateReceipt{ObservedAt: fixtureTime.Add(-time.Minute), Children: []TaskID{c.ID}}
	for _, project := range []Task{p, createTask(t, local, other)} {
		change, event := deliveryWrite(aggregateDelivery, buildIndexKey(project.ProjectID, project.ID), fixture)
		require(t, db.WriteIf(nil, []store.Change{change}, []store.NewEvent{event}))
	}
	now := fixtureTime.Add(time.Hour)
	local = NewLocal(db, func() time.Time { return now })
	span := MetricsQuery{ProjectID: owner, From: fixtureTime.Add(-time.Hour), To: now}
	value, err := local.QueryMetrics(t.Context(), span)
	require(t, err)
	assertEqual(t, value.History.LegacyAggregateReceipts, uint64(1))
	assertEqual(t, value.AggregateParents.Delivered, uint64(1))
	assertEqual(t, value.Implementation.Delivered, uint64(0))
	damageDeliveryFixture(t, db, aggregateDelivery, buildIndexKey(owner, p.ID), []byte("invalid"))
	_, err = local.QueryMetrics(t.Context(), span)
	assertError(t, err, store.ErrCorrupt)
}

type metricsCancelAfter struct {
	context.Context
	checks int
}

func (c *metricsCancelAfter) Err() error {
	c.checks--
	if c.checks <= 0 {
		return context.Canceled
	}
	return nil
}

func TestMetricsClockMovesBeforeSnapshot(t *testing.T) {
	local, db := backendFixture(t)
	owner := projectID(1)
	createProject(t, local, owner)
	now := fixtureTime
	shifted := NewLocal(db, func() time.Time {
		at := now
		now = now.Add(-time.Hour)
		return at
	})
	_, err := shifted.QueryMetrics(t.Context(), MetricsQuery{ProjectID: owner, From: fixtureTime.Add(-time.Hour), To: fixtureTime})
	assertError(t, err, ErrInvalid)
}

func TestMetricsCancellationStopsProjectionOrReplay(t *testing.T) {
	local, db := backendFixture(t)
	owner := projectID(1)
	createProject(t, local, owner)
	span := MetricsQuery{ProjectID: owner, From: fixtureTime.Add(-time.Hour), To: fixtureTime}
	_, err := local.QueryMetrics(&metricsCancelAfter{Context: t.Context(), checks: 2}, span)
	assertError(t, err, context.Canceled)
	_, err = local.QueryMetrics(t.Context(), span)
	require(t, err)
	err = db.ReadRecords(func(v store.RecordView) error {
		_, err := projectMetricValues(&metricsCancelAfter{Context: t.Context(), checks: 1}, v, span, nil, fixtureTime)
		return err
	})
	assertError(t, err, context.Canceled)
	err = db.ReadRecords(func(v store.RecordView) error {
		_, err := projectMetricValues(&metricsCancelAfter{Context: t.Context(), checks: 2}, v, span, nil, fixtureTime)
		return err
	})
	assertError(t, err, context.Canceled)
}

func TestMetricsImplementationCycleStartsAtBuildQueue(t *testing.T) {
	_, db, _, repository, commit, task := repositoryHandoffFixture(t)
	owner := repository.ProjectID
	now := fixtureTime.Add(2 * time.Hour)
	local := NewLocal(db, func() time.Time { return now })
	artifacts, err := OpenArtifacts(local, t.TempDir())
	require(t, err)
	enableEligibilityProject(t, local, owner)
	review := releaseReviewFixture(t, local, task, commit, planArtifact(t, artifacts, task))
	task, _, err = local.RecordHumanDecisionWithSource(owner, task.ID, task.Revision, review, repository)
	require(t, err)
	now = fixtureTime.Add(3 * time.Hour)
	task = advance(t, local, task, StartBuild, task.PR)
	pull := intakeSubject(51)
	task = advance(t, local, task, ReportBuildReady, pull.revision())
	merge := pendingPull(pull)
	merge.State, merge.Merge.Revision = PRMerged, commit
	require(t, local.RecordPRObservation(t.Context(), task, PRObservation{}, merge, nil))
	ledger := local.Reservations(reservationSettings(t, ""))
	probe := startFixtureProbe(t, ledger, owner)
	view := finishFixtureProbe(t, local, probe, fixtureDeliveryScript)
	_, err = local.AcceptProbe(owner, probe.ID, view.Token)
	require(t, err)
	now = fixtureTime.Add(6 * time.Hour)
	launch, err := ledger.BeginDelivery(owner, task.ID, pull.Pull)
	require(t, err)
	require(t, local.StartDelivery(launch.Attempt))
	actual := now.Add(-time.Hour)
	result := DeliveryResult{State: DeliveryDeployed, Revision: commit, DeploymentID: "fixture-rollout",
		ActualAt: actual, Evidence: []string{"confirmed"}}
	require(t, local.FinishDelivery(launch.Attempt, true, "", &result))
	now = now.Add(time.Hour)
	span := MetricsQuery{ProjectID: owner, From: actual, To: now}
	value, err := local.QueryMetrics(t.Context(), span)
	require(t, err)
	assertEqual(t, value.Implementation.Delivered, uint64(1))
	assertEqual(t, value.Implementation.ActualDeliveryTime, uint64(1))
	assertEqual(t, value.Implementation.BuildCycle, DurationMetrics{Samples: 1, TotalSeconds: 3 * 3600})
	assertEqual(t, value.Implementation.LeadTime, DurationMetrics{Samples: 1, TotalSeconds: actual.Sub(task.CreatedAt).Seconds()})
	assertEqual(t, value.Implementation.WIPAtEnd, uint64(0))
	contradiction := AuditEvent{Kind: "workflow.qa_started", ProjectID: owner, TaskID: task.ID,
		At: span.To.Add(-time.Minute), Phase: PhaseQA, Status: StatusRunning, PreviousPhase: PhaseShaping, PreviousStatus: StatusQueued}
	require(t, commitTracking(db, nil, nil, contradiction))
	gapped, err := local.QueryMetrics(t.Context(), span)
	require(t, err)
	assertEqual(t, gapped.History.WorkflowGaps, uint64(1))
	assertEqual(t, gapped.Implementation.BuildCycle, DurationMetrics{Unknown: 1})
	assertEqual(t, gapped.Implementation.LeadTime, DurationMetrics{Unknown: 1})

}

func TestMetricsReplayExplicitlyReopensKnownQAHead(t *testing.T) {
	f := newDeliveryFixture(t)
	task, pull := f.task(t, 19)
	f.accept(t, fixtureDeliveryScript, nil)
	*f.now = f.now.Add(time.Hour)
	launch := f.launch(t, task, pull)
	result := f.result()
	require(t, f.local.FinishDelivery(launch, true, "", &result))
	*f.now = f.now.Add(time.Hour)
	task, err := f.local.GetTask(task.ProjectID, task.ID)
	require(t, err)
	_, err = f.local.UpdatePRRevision(task.ProjectID, task.ID, task.Revision, PRRevision{Identity: task.PR.Identity, Revision: "new-head"})
	require(t, err)
	*f.now = f.now.Add(time.Hour)
	value, err := f.local.QueryMetrics(t.Context(), MetricsQuery{ProjectID: task.ProjectID, From: fixtureTime, To: *f.now})
	require(t, err)
	assertEqual(t, value.ExternalPRReviews.Delivered, uint64(1))
	assertEqual(t, value.ExternalPRReviews.WIPAtEnd, uint64(1))
	assertEqual(t, value.ExternalPRReviews.WIPTaskSeconds, 7200.0)
}

func TestMetricsInvalidFinishCannotSupplyScopedEvidence(t *testing.T) {
	for _, fault := range []string{"run missing", "wrong window", "missing observation", "wrong scope", "no linked defect", "wrong signature"} {
		t.Run(fault, func(t *testing.T) {
			f := newTADFixture(t)
			schedule, route := readyTADFixture(t, f)
			owner, task := f.task.ProjectID, f.task.ID
			ledger := f.local.Reservations(reservationSettings(t, ""))
			a, err := ledger.BeginTAD(owner, task, schedule.ID, 1, route)
			require(t, err)
			a.Outcome, a.LaunchAt = TADPassed, a.ReservedAt
			a.FinishedAt, a.ObservedAt = a.ReservedAt.Add(time.Second), a.ReservedAt.Add(time.Second)
			a.Evidence = &InboxArtifactRef{ID: ArtifactID(taskID(4)), Version: 1}
			reading := TADReading{Deployment: schedule.DeploymentID, Revision: schedule.Subject.MergedRevision,
				Environment: f.input.Environment, Service: fixtureTADCheck.Service, Value: fixtureTADCheck.Expected}
			a.Readings = []TADObservation{{Check: fixtureTADCheck.ID, ToolID: "fixture", Outcome: TADPassed, Reading: &reading}}
			switch fault {
			case "run missing":
				a.RunID = "run_deadbeefdeadbeefdeadbeefdeadbeef"
			case "wrong window":
				a.Window = len(schedule.Jobs) + 1
			case "missing observation":
				a.ObservedAt = time.Time{}
			case "wrong scope":
				reading.Service = "other-service"
			case "no linked defect":
				a.Outcome, a.Readings[0].Outcome = TADDefect, TADDefect
				a.Readings[0].DefectTask = taskID(19)
			case "wrong signature":
				reading.Value = "unreviewed"
			}
			require(t, f.db.WriteIf(nil, nil, []store.NewEvent{{Namespace: tadAttempts(owner), Data: tadRaw(t, a)}}))
			_, err = f.local.QueryMetrics(t.Context(), MetricsQuery{ProjectID: owner, From: fixtureTime.Add(-time.Hour), To: *f.now})
			assertError(t, err, store.ErrCorrupt)
		})
	}
}

func TestMetricsBackdatedParentChangeExposesWorkflowGap(t *testing.T) {
	local, db := backendFixture(t)
	owner := projectID(1)
	createProject(t, local, owner)
	parent := createTask(t, local, owner)
	child := createTask(t, local, owner)
	backdated := NewLocal(db, func() time.Time { return fixtureTime.Add(-time.Minute) })
	require(t, backdated.AttachTask(owner, child.ID, parent.ID))
	after := fixtureTime.Add(time.Hour)
	local = NewLocal(db, func() time.Time { return after })
	value, err := local.QueryMetrics(t.Context(), MetricsQuery{ProjectID: owner, From: fixtureTime, To: after})
	require(t, err)
	assertEqual(t, value.History.WorkflowGaps, uint64(1))
	assertEqual(t, value.AggregateParents.QueueSeconds, 3600.0)
	assertEqual(t, value.Implementation.QueueSeconds, 3600.0)
}

func TestMetricsUsesLocalTodoistIntakeAndRetainsUnknownOrigin(t *testing.T) {
	local, db := backendFixture(t)
	owner := projectID(1)
	createProject(t, local, owner)
	_, intake, err := local.PrepareTodoistTask(owner, "", 0, TaskDraft{Title: "Remote report", Description: "Provider content"}, "")
	require(t, err)
	require(t, db.WriteIf(intake.Conditions, intake.Changes, intake.Events))
	now := fixtureTime.Add(time.Hour)
	local = NewLocal(db, func() time.Time { return now })
	value, err := local.QueryMetrics(t.Context(), MetricsQuery{ProjectID: owner, From: fixtureTime.Add(-time.Hour), To: now})
	require(t, err)
	assertEqual(t, value.History.ImportedTasks, uint64(1))
	assertEqual(t, value.Implementation.QueueSeconds, 3600.0)
	assertEqual(t, value.Implementation.Delivered, uint64(0))
	assertEqual(t, value.Implementation.WIPAtEnd, uint64(0))
}
