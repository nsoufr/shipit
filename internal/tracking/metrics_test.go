package tracking

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/flow"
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
	shaping, build := value.Phases[1], value.Phases[2]
	assertEqual(t, shaping.StatusSeconds, map[Status]float64{StatusQueued: 7200, StatusRunning: 7200,
		StatusWaitingForUser: 7200, StatusBlocked: 3600, StatusFailed: 0, StatusComplete: 0})
	assertEqual(t, shaping.Seconds, 25200.0)
	assertEqual(t, shaping.Throughput, uint64(1))
	assertEqual(t, build.Seconds, 18000.0)
	assertEqual(t, build.StatusSeconds[StatusQueued], 7200.0)
	assertEqual(t, build.Throughput, uint64(1))
	assertEqual(t, value.HistoryGaps, uint64(0))

	query.To = fixtureTime.Add(4 * time.Hour)
	earlier, err := local.QueryMetrics(t.Context(), query)
	require(t, err)
	assertEqual(t, earlier.Phases[1].Seconds, 10800.0)
	assertEqual(t, earlier.Phases[1].StatusSeconds[StatusWaitingForUser], 3600.0)
	assertEqual(t, earlier.Phases[1].Throughput, uint64(0))
	assertEqual(t, earlier.EvidenceWatermark, value.EvidenceWatermark)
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
		assertEqual(t, result.Phases[0].StatusSeconds[StatusQueued], 3600.0)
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
	assertEqual(t, empty.Phases[0].QueuedAtEnd, uint64(0))
	assertEqual(t, empty.Phases[0].StatusSeconds[StatusQueued], 0.0)
	window.ProjectID = projectID(2)
	_, err = local.QueryMetrics(t.Context(), window)
	assertError(t, err, ErrNotFound)
	window.ProjectID = owner
	unpaired := AuditEvent{Kind: "workflow.shaping_started", TaskID: taskID(9), ProjectID: owner,
		At: start, Phase: PhaseShaping, Status: StatusRunning, PreviousPhase: PhaseShaping, PreviousStatus: StatusQueued}
	require(t, commitTracking(db, nil, nil, unpaired))
	report, err := local.QueryMetrics(t.Context(), window)
	require(t, err)
	assertEqual(t, report.HistoryGaps, uint64(1))
	assertEqual(t, report.Phases[1].QueuedAtEnd, uint64(0))
	assertEqual(t, report.Phases[1].StatusSeconds[StatusRunning], 3600.0)
}

func TestMetricsProjectionFailsAtomicallyOnDamagedEvidence(t *testing.T) {
	local, db := backendFixture(t)
	owner := projectID(1)
	createProject(t, local, owner)
	createTask(t, local, owner)
	require(t, db.WriteIf(nil, nil, []store.NewEvent{{Namespace: auditNamespace, Data: []byte("broken row")}}))
	_, err := local.QueryMetrics(t.Context(), MetricsQuery{ProjectID: owner, From: fixtureTime.Add(-time.Hour), To: fixtureTime})
	assertError(t, err, store.ErrCorrupt)
	require(t, db.ReadRecords(func(view store.RecordView) error {
		checkpoint, err := readMetricCheckpoint(view)
		require(t, err)
		assertEqual(t, checkpoint, uint64(0))
		rows, _ := view.Scan(metricNamespace(owner), "", 1)
		assertEqual(t, len(rows), 0)
		return nil
	}))
}

func TestMetricsRejectsInvalidCheckpointAndCorruptFact(t *testing.T) {
	for _, fault := range []string{"malformed checkpoint", "future checkpoint", "malformed fact", "empty fact", "invalid audit"} {
		t.Run(fault, func(t *testing.T) {
			local, db := backendFixture(t)
			owner := projectID(1)
			createProject(t, local, owner)
			createTask(t, local, owner)
			window := MetricsQuery{ProjectID: owner, From: fixtureTime.Add(-time.Hour), To: fixtureTime}
			switch fault {
			case "malformed checkpoint":
				damageDeliveryFixture(t, db, metricCheckpoint, "source", []byte("invalid"))
			case "future checkpoint":
				damageDeliveryFixture(t, db, metricCheckpoint, "source", []byte("999999"))
			case "malformed fact", "empty fact":
				_, err := local.QueryMetrics(t.Context(), window)
				require(t, err)
				payload := []byte("invalid")
				if fault == "empty fact" {
					payload = []byte("{}")
				}
				damageDeliveryFixture(t, db, metricNamespace(owner), versionKey(2), payload)
			case "invalid audit":
				require(t, db.WriteIf(nil, nil, []store.NewEvent{{Namespace: auditNamespace, Data: []byte("invalid")}}))
			}
			_, err := local.QueryMetrics(t.Context(), window)
			assertError(t, err, store.ErrCorrupt)
		})
	}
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
	for _, checks := range []int{2, 3} {
		_, err := local.QueryMetrics(&metricsCancelAfter{Context: t.Context(), checks: checks}, span)
		assertError(t, err, context.Canceled)
	}
	var err error
	_, err = local.QueryMetrics(t.Context(), span)
	require(t, err)
	err = db.ReadRecords(func(v store.RecordView) error {
		_, err := projectMetricValues(&metricsCancelAfter{Context: t.Context(), checks: 1}, v, span, flow.Default())
		return err
	})
	assertError(t, err, context.Canceled)
	err = db.ReadRecords(func(v store.RecordView) error {
		_, err := projectMetricValues(&metricsCancelAfter{Context: t.Context(), checks: 2}, v, span, flow.Default())
		return err
	})
	assertError(t, err, context.Canceled)
}

func TestMetricsUsesLocalTodoistIntakeAndRetainsUnknownOrigin(t *testing.T) {
	local, db := backendFixture(t)
	owner := projectID(1)
	createProject(t, local, owner)
	_, intake, err := local.PrepareTodoistTask(owner, "", 0, TaskDraft{Title: "Remote report", Description: "Provider content"}, "", Task{Phase: PhaseBacklog, Status: StatusQueued})
	require(t, err)
	require(t, db.WriteIf(intake.Conditions, intake.Changes, intake.Events))
	now := fixtureTime.Add(time.Hour)
	local = NewLocal(db, func() time.Time { return now })
	value, err := local.QueryMetrics(t.Context(), MetricsQuery{ProjectID: owner, From: fixtureTime.Add(-time.Hour), To: now})
	require(t, err)
	assertEqual(t, value.ImportedTasks, uint64(1))
	assertEqual(t, value.Phases[0].StatusSeconds[StatusQueued], 3600.0)
	assertEqual(t, value.Phases[0].Throughput, uint64(0))
	assertEqual(t, value.Phases[0].QueuedAtEnd, uint64(1))
}
