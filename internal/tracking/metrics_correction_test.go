package tracking

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/flow"
	"github.com/contribyard/shipit/internal/store"
)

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
	f := openLegacyHistory(t)
	schedule := *f.Monitoring.Schedule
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
			replay := newMetricReplay(query, flow.Default())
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
	replay := newMetricReplay(query, flow.Default())
	replay.tasks[id] = &metricTask{since: query.From}
	assertError(t, replay.finish(&metricsCancelAfter{Context: t.Context(), checks: 1}), context.Canceled)
	assertError(t, replay.finish(&metricsCancelAfter{Context: t.Context(), checks: 2}), context.Canceled)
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
