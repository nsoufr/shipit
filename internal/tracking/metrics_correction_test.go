package tracking

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/store"
)

func TestMetricsLegacyAggregateKeepsAuditedReopening(t *testing.T) {
	local, db := backendFixture(t)
	owner := projectID(1)
	createProject(t, local, owner)
	parent := createTask(t, local, owner)
	parent = advance(t, local, parent, QueueShaping, parent.PR)
	child := createTask(t, local, owner)
	require(t, local.AttachTask(owner, child.ID, parent.ID))
	at := func(hours int) time.Time { return fixtureTime.Add(time.Duration(hours) * time.Hour) }
	reopen := AuditEvent{Kind: "workflow.decision", TaskID: parent.ID, ProjectID: owner, At: at(2),
		Phase: PhaseShaping, Status: StatusQueued, PreviousPhase: PhaseShaping, PreviousStatus: StatusQueued, DecisionAction: ReturnToShaping}
	require(t, commitTracking(db, nil, nil, reopen))
	// A legacy record and its unscoped event do not establish source order.
	for _, id := range []TaskID{parent.ID, taskID(19)} {
		change, event := deliveryWrite(aggregateDelivery, buildIndexKey(owner, id), aggregateReceipt{
			Children: []TaskID{child.ID}, ObservedAt: at(1)})
		require(t, db.Write([]store.Change{change}, []store.NewEvent{event}))
	}
	local = NewLocal(db, func() time.Time { return at(3) })
	value, err := local.QueryMetrics(t.Context(), MetricsQuery{ProjectID: owner, From: at(0), To: at(3)})
	require(t, err)
	assertEqual(t, value.AggregateParents.WIPTaskSeconds, 7200.0)
	assertEqual(t, value.AggregateParents.WIPAtEnd, uint64(1))
	assertEqual(t, value.AggregateParents.Delivered, uint64(2))
	assertEqual(t, value.AggregateParents.Rework[ReturnToShaping], uint64(1))
	assertEqual(t, value.History.LegacyAggregateReceipts, uint64(2))
}

func TestMetricsLaggingQueryCancellationDoesNotAdvanceCheckpoint(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.db")
	db := openFixture(t, path)
	local := NewLocal(db, func() time.Time { return fixtureTime })
	owner := projectID(1)
	createProject(t, local, owner)
	query := MetricsQuery{ProjectID: owner, From: fixtureTime.Add(-time.Hour), To: fixtureTime}
	first, err := local.QueryMetrics(t.Context(), query)
	require(t, err)
	createTask(t, local, owner)
	held, release, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		done <- db.WriteFromView(func(store.RecordView) ([]store.Change, []store.NewEvent, error) {
			close(held)
			<-release
			return nil, nil, nil
		})
	}()
	<-held
	defer func() {
		if release != nil {
			close(release)
			require(t, <-done)
		}
	}()
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	type result struct {
		report MetricsReport
		err    error
	}
	got := make(chan result, 1)
	go func() {
		r, err := local.QueryMetrics(ctx, query)
		got <- result{r, err}
	}()
	select {
	case value := <-got:
		assertError(t, value.err, context.DeadlineExceeded)
		assertEqual(t, value.report.MetricsValues, (*MetricsValues)(nil))
	case <-time.After(500 * time.Millisecond):
		t.Fatal("lagging query waited on writer past its deadline")
	}
	close(release)
	require(t, <-done)
	release = nil
	require(t, db.ReadRecords(func(view store.RecordView) error {
		checkpoint, err := readMetricCheckpoint(view)
		require(t, err)
		assertEqual(t, checkpoint, first.EvidenceWatermark)
		return nil
	}))
	require(t, db.Close())
	db = openFixture(t, path)
	local = NewLocal(db, func() time.Time { return fixtureTime })
	report, err := local.QueryMetrics(t.Context(), query)
	require(t, err)
	assertEqual(t, report.CaughtUp, true)
	if report.EvidenceWatermark <= first.EvidenceWatermark {
		t.Fatal("restarted query did not classify pending evidence")
	}
}

func TestMetricsTADScheduleRejectsContradictoryCancellation(t *testing.T) {
	f := newTADFixture(t)
	schedule, _ := readyTADFixture(t, f)
	job := &schedule.Jobs[len(schedule.Jobs)-1]
	job.Revision++
	job.State = TADSuperseded
	if !schedule.Valid() {
		t.Fatal("legacy absent timestamp rejected")
	}
	job.SupersededAt = job.Due.Add(time.Second)
	if !schedule.Valid() {
		t.Fatal("after-due supersession rejected")
	}
	job.SupersededAt = job.Due.Add(-time.Second)
	if !schedule.Valid() {
		t.Fatal("prospective supersession rejected")
	}
	job.SupersededAt = schedule.CreatedAt.Add(-time.Second)
	if schedule.Valid() {
		t.Fatal("supersession before schedule creation accepted")
	}
	job.SupersededAt = job.Due.In(time.FixedZone("fixture non-UTC", 3600))
	if schedule.Valid() {
		t.Fatal("non-UTC supersession accepted")
	}
}

func TestMetricsReplayStopsBeforeReturningIncompleteValues(t *testing.T) {
	local, db := backendFixture(t)
	owner := projectID(1)
	createProject(t, local, owner)
	createTask(t, local, owner)
	query := MetricsQuery{ProjectID: owner, From: fixtureTime.Add(-time.Hour), To: fixtureTime}
	_, err := local.QueryMetrics(t.Context(), query)
	require(t, err)
	require(t, db.ReadRecords(func(view store.RecordView) error {
		for _, budget := range []metricReplayBudget{{rows: 0, bytes: 4096}, {rows: 10, bytes: 1}} {
			replay := newMetricReplay(query, nil)
			assertError(t, replay.readFacts(t.Context(), view, &budget), ErrMetricsEvidenceLimit)
			assertEqual(t, len(replay.tasks), 0)
		}
		return nil
	}))
}

func TestMetricsCancellationDuringFinalization(t *testing.T) {
	owner := projectID(1)
	query := MetricsQuery{ProjectID: owner, From: fixtureTime.Add(-time.Hour), To: fixtureTime}
	id := taskID(9)
	replay := newMetricReplay(query, nil)
	replay.tasks[id] = &metricTask{since: query.From}
	replay.legacy = map[TaskID]metricDelivery{id: {Task: id, Confirmed: query.From.Add(time.Minute)}}
	replay.deliveries[id] = metricDelivery{Task: id}
	replay.aggregates[id] = metricDelivery{Task: id}
	replay.deployments["fixture"] = deploymentFact{}
	for checks := 1; checks <= 5; checks++ {
		assertError(t, replay.finishFlow(&metricsCancelAfter{Context: t.Context(), checks: checks}), context.Canceled)
		// An earlier cancellation may have consumed the pending legacy entry.
		replay.legacy[id] = metricDelivery{Task: id, Confirmed: query.From.Add(time.Minute)}
	}
	replay.attempts = []metricAttempt{{Schedule: "known", Run: "fixture", Finished: query.From, Observed: query.From,
		Outcome: TADDefect, Checks: []metricCheck{{Scope: "fixture", Outcome: TADDefect, Defect: id}}}}
	replay.schedules["known"] = metricSchedule{Created: query.From, Task: id, Windows: []metricWindow{{Due: query.From}}}
	for checks := 1; checks <= 4; checks++ {
		assertError(t, replay.finishMonitoring(&metricsCancelAfter{Context: t.Context(), checks: checks}, fixtureTime), context.Canceled)
	}
}

func TestMetricsMaterializedActiveWindowRejectsCancellation(t *testing.T) {
	local, db := backendFixture(t)
	owner := projectID(1)
	createProject(t, local, owner)
	query := MetricsQuery{ProjectID: owner, From: fixtureTime.Add(-time.Hour), To: fixtureTime}
	_, err := local.QueryMetrics(t.Context(), query)
	require(t, err)
	raw := tadRaw(t, metricFact{Schedule: &metricSchedule{ID: "fixture", Task: taskID(9), Created: query.From,
		Windows: []metricWindow{{Due: fixtureTime.Add(-time.Minute), CanceledAt: query.From}}}})
	damageDeliveryFixture(t, db, metricNamespace(owner), versionKey(2), raw)
	report, err := local.QueryMetrics(t.Context(), query)
	assertError(t, err, store.ErrCorrupt)
	assertEqual(t, report.CaughtUp, false)
	assertEqual(t, report.MetricsValues, (*MetricsValues)(nil))
}

type metricsContextHook struct {
	context.Context
	onErrorCheck func()
	onDone       func()
}

func (ctx metricsContextHook) Err() error {
	if ctx.onErrorCheck != nil {
		ctx.onErrorCheck()
	}
	return ctx.Context.Err()
}

func (ctx metricsContextHook) Done() <-chan struct{} {
	if ctx.onDone != nil {
		ctx.onDone()
	}
	return ctx.Context.Done()
}

func TestMetricsVerifiesCheckpointInEachSnapshot(t *testing.T) {
	local, db := backendFixture(t)
	owner := projectID(1)
	createProject(t, local, owner)
	query := MetricsQuery{ProjectID: owner, From: fixtureTime.Add(-time.Hour), To: fixtureTime}
	_, err := local.QueryMetrics(t.Context(), query)
	require(t, err)

	// Observe damage that appears after the read-only current check and
	// before the report snapshot.
	ctx := metricsContextHook{Context: t.Context(), onErrorCheck: func() {
		damageDeliveryFixture(t, db, metricCheckpoint, "source", []byte("damaged"))
	}}
	report, err := local.QueryMetrics(ctx, query)
	assertError(t, err, store.ErrCorrupt)
	assertEqual(t, report.MetricsValues, (*MetricsValues)(nil))

	change, event := deliveryWrite(metricCheckpoint, "source", uint64(1))
	require(t, db.Write([]store.Change{change}, []store.NewEvent{event}))
	require(t, db.Write(nil, []store.NewEvent{{Namespace: "pending"}}))
	// The writer snapshot must revalidate the checkpoint observed before
	// obtaining the permit.
	var damage synchronizeMetricsWriter
	damage.begin(t, db, []store.Change{{Namespace: metricCheckpoint, Key: "source", Value: []byte("damaged")}},
		[]store.NewEvent{{Namespace: metricCheckpoint}})
	waiting := make(chan struct{})
	probe := metricsContextHook{Context: t.Context(), onDone: func() { close(waiting) }}
	completed := make(chan error, 1)
	go func() {
		_, err := local.QueryMetrics(probe, query)
		completed <- err
	}()
	select {
	case <-waiting:
	case err := <-completed:
		t.Fatalf("query skipped the lagging writer path: %v", err)
	case <-time.After(time.Second):
		t.Fatal("query did not arrive at the writer permit")
	}
	damage.end(t)
	assertError(t, <-completed, store.ErrCorrupt)
}

type synchronizeMetricsWriter struct {
	release chan struct{}
	done    chan error
}

func (w *synchronizeMetricsWriter) begin(t *testing.T, db *store.Store, changes []store.Change, events []store.NewEvent) {
	t.Helper()
	held := make(chan struct{})
	release, done := make(chan struct{}), make(chan error, 1)
	w.release, w.done = release, done
	go func() {
		done <- db.WriteFromView(func(store.RecordView) ([]store.Change, []store.NewEvent, error) {
			close(held)
			<-release
			return changes, events, nil
		})
	}()
	<-held
	t.Cleanup(func() {
		if w.release != nil {
			w.end(t)
		}
	})
}

func (w *synchronizeMetricsWriter) end(t *testing.T) {
	t.Helper()
	close(w.release)
	w.release = nil
	require(t, <-w.done)
}

func TestMetricsReplayCancellationAcrossLegacyPass(t *testing.T) {
	local, db := backendFixture(t)
	owner := projectID(1)
	createProject(t, local, owner)
	parent := createTask(t, local, owner)
	query := MetricsQuery{ProjectID: owner, From: fixtureTime.Add(-time.Hour), To: fixtureTime}
	change, event := deliveryWrite(aggregateDelivery, buildIndexKey(owner, parent.ID),
		aggregateReceipt{ObservedAt: query.From.Add(time.Minute), Children: []TaskID{taskID(2)}})
	require(t, db.Write([]store.Change{change}, []store.NewEvent{event}))
	_, err := local.QueryMetrics(&metricsCancelAfter{Context: t.Context(), checks: 3}, query)
	assertError(t, err, context.Canceled)
	_, err = local.QueryMetrics(t.Context(), query)
	require(t, err)
	require(t, db.ReadRecords(func(view store.RecordView) error {
		for _, checks := range []int{3, 4} {
			values, err := projectMetricValues(&metricsCancelAfter{Context: t.Context(), checks: checks}, view, query, nil, fixtureTime)
			assertError(t, err, context.Canceled)
			assertEqual(t, values, (*MetricsValues)(nil))
		}
		m := newMetricReplay(query, nil)
		budget := metricReplayBudget{rows: 1, bytes: 1}
		receipts, err := m.legacyAggregates(t.Context(), view, &budget)
		assertError(t, err, ErrMetricsEvidenceLimit)
		assertEqual(t, len(receipts), 0)
		return nil
	}))
}

func TestMetricsLegacyReceiptAmbiguousOrderRemainsGap(t *testing.T) {
	id := taskID(1)
	at := fixtureTime.Add(-time.Hour)
	query := MetricsQuery{ProjectID: projectID(1), From: at, To: fixtureTime}
	for _, confirmation := range []time.Time{at, at.Add(time.Minute)} {
		m := newMetricReplay(query, nil)
		m.legacy = map[TaskID]metricDelivery{id: {Task: id, Confirmed: confirmation}}
		m.tasks[id] = &metricTask{since: at.Add(time.Minute), phase: PhaseShaping, status: StatusQueued}
		if confirmation.Equal(m.tasks[id].since) {
			m.workflow(metricWorkflow{Task: id, At: confirmation, Position: PhaseShaping, Status: StatusQueued,
				Before: PhaseShaping, Prior: StatusQueued, Decision: ReturnToShaping})
		}
		require(t, m.finishFlow(t.Context()))
		assertEqual(t, m.values.History.WorkflowGaps, uint64(1))
	}
}
