package tracking

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/flow"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
)

func TestDailyReportCalendarDefaultsAndPartialWindow(t *testing.T) {
	db := openFixture(t, filepath.Join(t.TempDir(), "reports.db"))
	now := dailyTestTime(t, "2025-11-02T04:00:00Z")
	local := NewLocal(db, func() time.Time { return now })
	owner := projectID(1)
	createProject(t, local, owner)
	createTask(t, local, owner)
	q := DailyReportQuery{ProjectID: owner, Date: "2025-11-02", Timezone: "America/New_York"}
	empty, err := local.QueryDailyReport(t.Context(), q, flow.Default())
	require(t, err)
	if !empty.Valid() || empty.Metrics != nil || empty.CompleteDay ||
		!strings.Contains(FormatDailyReport(empty), "No time has elapsed") {
		t.Fatalf("empty partial day presented metric aggregates: %+v", empty)
	}
	now = now.Add(time.Hour)
	partial, err := local.QueryDailyReport(t.Context(), q, flow.Default())
	require(t, err)
	if !partial.Valid() || partial.CompleteDay || partial.Metrics.To != now || partial.Metrics.Phases[0].StatusSeconds[StatusQueued] != 3600 {
		t.Fatalf("in-progress day lost its elapsed window: %+v", partial)
	}
	now = now.Add(24 * time.Hour)
	dailySet(t, local, owner, q.Timezone, "08:00")
	report, err := local.QueryDailyReport(t.Context(), DailyReportQuery{ProjectID: owner}, flow.Default())
	require(t, err)
	if !report.Valid() || !report.CompleteDay || report.Date != q.Date || report.Timezone != q.Timezone ||
		report.DayEnd.Sub(report.DayStart) != 25*time.Hour || report.Metrics.Phases[0].StatusSeconds[StatusQueued] != 90000 {
		t.Fatalf("disabled setup did not supply the completed 25-hour day: %+v", report)
	}
	for _, date := range []string{"2025-11-2", "2025-11-04", "0000-01-01"} {
		q.Date = date
		_, err := local.QueryDailyReport(t.Context(), q, flow.Default())
		assertError(t, err, ErrInvalid)
	}
	q = DailyReportQuery{ProjectID: owner, Timezone: "America/St_Johns", Date: "1988-10-30"}
	_, err = local.QueryDailyReport(t.Context(), q, flow.Default())
	assertError(t, err, ErrDailyCalendar)
	q.Timezone, q.Date = "Pacific/Apia", "2011-12-30"
	_, err = local.QueryDailyReport(t.Context(), q, flow.Default())
	assertError(t, err, ErrDailyCalendar)
	now = dailyTestTime(t, "2011-12-30T20:00:00Z") // local December 31 follows December 29
	q.Date = ""
	skipped, err := local.QueryDailyReport(t.Context(), q, flow.Default())
	require(t, err)
	assertEqual(t, skipped.Date, "2011-12-29")
}

func defaultReportFlow(project.ID) flow.Definition { return flow.Default() }

func dailySet(t *testing.T, local *Local, owner project.ID, zone, clock string) DailySchedule {
	t.Helper()
	s, err := local.ChangeDailySchedule(t.Context(), DailyScheduleChange{
		Action: DailyScheduleSet, ProjectID: owner, Timezone: zone, LocalTime: clock,
	})
	require(t, err)
	return s
}

func dailyEnable(t *testing.T, local *Local, owner project.ID) DailySchedule {
	t.Helper()
	s, err := local.ChangeDailySchedule(t.Context(), DailyScheduleChange{Action: DailyScheduleEnable, ProjectID: owner})
	require(t, err)
	return s
}

func dailyList(t *testing.T, local *Local, owner project.ID) []InboxEntry {
	t.Helper()
	page, err := local.ListInboxEntries(owner, InboxFilter{}, PageRequest{})
	require(t, err)
	return page.Items
}

func dailyTick(t *testing.T, local *Local) {
	t.Helper()
	next, err := local.TickDailyReports(t.Context(), "", defaultReportFlow)
	require(t, err)
	assertEqual(t, next, project.ID(""))
}

func TestDailySchedulePublicationReplaysAcrossClockAndRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "restart.db")
	db := openFixture(t, path)
	now := dailyTestTime(t, "2025-11-01T18:00:00Z")
	clock := func() time.Time { return now }
	local := NewLocal(db, clock)
	owner := projectID(1)
	createProject(t, local, owner)
	createTask(t, local, owner)
	disabled := dailySet(t, local, owner, "America/New_York", "01:30")
	assertEqual(t, disabled.Enabled, false)
	dailyTick(t, local)
	assertEqual(t, len(dailyList(t, local, owner)), 0)
	enabled := dailyEnable(t, local, owner)
	assertEqual(t, enabled.Version, uint64(2))
	dailyTick(t, local)
	assertEqual(t, len(dailyList(t, local, owner)), 0)
	now = dailyTestTime(t, "2025-11-02T05:29:59Z")
	dailyTick(t, local)
	assertEqual(t, len(dailyList(t, local, owner)), 0)

	now = now.Add(time.Second)
	var parallel sync.WaitGroup
	for range 6 {
		parallel.Go(func() {
			if _, err := local.TickDailyReports(t.Context(), "", defaultReportFlow); err != nil {
				t.Error(err)
			}
		})
	}
	parallel.Wait()
	entries := dailyList(t, local, owner)
	assertEqual(t, len(entries), 1)
	item := entries[0]
	snapshot, err := local.GetPublishedDailyReport(owner, item.ID)
	require(t, err)
	assertEqual(t, snapshot.Date, "2025-11-01")
	assertEqual(t, snapshot.ScheduledAt, now)
	assertEqual(t, snapshot.PublishedAt, now)
	assertEqual(t, snapshot.ScheduleVersion, enabled.Version)
	assertEqual(t, snapshot.Metrics.Phases[0].StatusSeconds[StatusQueued], 36000.0)
	assertEqual(t, item.Read, (*InboxRead)(nil))
	assertEqual(t, item.Resolution, (*InboxResolution)(nil))
	ack, err := local.AcknowledgeInboxEntry(owner, item.ID, item.Revision, "Report reader")
	require(t, err)
	assertEqual(t, ack.Resolution, (*InboxResolution)(nil))
	resolved, err := local.ResolveInboxEntry(owner, item.ID, ack.Revision, InboxResolutionInput{Actor: "Different reader", Disposition: InboxDismissed})
	require(t, err)
	assertEqual(t, *resolved.Read, *ack.Read)
	retrieved, err := local.GetPublishedDailyReport(owner, item.ID)
	require(t, err)
	assertEqual(t, retrieved, snapshot)

	require(t, db.Close())
	db = openFixture(t, path)
	local = NewLocal(db, clock)
	now = dailyTestTime(t, "2025-11-02T06:30:00Z") // second wall-clock 01:30
	dailyTick(t, local)
	assertEqual(t, len(dailyList(t, local, owner)), 1)
	now = dailyTestTime(t, "2025-11-03T04:00:00Z")
	changed := dailySet(t, local, owner, "UTC", "05:00")
	assertEqual(t, changed.LastPublishedDate, snapshot.Date)
	now = dailyTestTime(t, "2025-11-08T08:00:00Z")
	dailyTick(t, local)
	entries = dailyList(t, local, owner)
	assertEqual(t, len(entries), 2) // one latest due slot after several missed days
	schedule, err := local.GetDailySchedule(owner)
	require(t, err)
	assertEqual(t, schedule.LastPublishedDate, "2025-11-07")
	now = dailyTestTime(t, "2025-11-05T06:00:00Z")
	dailyTick(t, local)
	assertEqual(t, len(dailyList(t, local, owner)), 2)

	old, err := local.GetPublishedDailyReport(owner, item.ID)
	require(t, err)
	assertEqual(t, old, snapshot)
	newView, err := local.QueryDailyReport(t.Context(), DailyReportQuery{ProjectID: owner, Date: snapshot.Date, Timezone: snapshot.Timezone}, flow.Default())
	require(t, err)
	if !newView.Metrics.AsOf.After(snapshot.Metrics.AsOf) || newView.Metrics.SourceWatermark <= snapshot.Metrics.SourceWatermark {
		t.Fatalf("fresh evidence observation failed to advance independently: %+v", newView)
	}
}

func TestDailyScheduleFencesStaleAndCanceledCalculation(t *testing.T) {
	db := openFixture(t, filepath.Join(t.TempDir(), "fence.db"))
	now := dailyTestTime(t, "2026-01-01T20:00:00Z")
	local := NewLocal(db, func() time.Time { return now })
	owner := projectID(1)
	createProject(t, local, owner)
	dailySet(t, local, owner, "UTC", "08:00")
	schedule := dailyEnable(t, local, owner)
	now = dailyTestTime(t, "2026-01-02T08:00:00Z")
	slot, err := schedule.dueSlot(now)
	require(t, err)
	result, err := local.dailyMetrics(t.Context(), owner, schedule.Timezone, slot.date, slot.interval, now, flow.Default())
	require(t, err)
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	assertError(t, local.commitDailyPublication(cancelled, schedule, slot, result), context.Canceled)
	assertEqual(t, len(dailyList(t, local, owner)), 0)
	now = now.Add(-time.Second)
	require(t, local.commitDailyPublication(t.Context(), schedule, slot, result))
	assertEqual(t, len(dailyList(t, local, owner)), 0)
	now = slot.expires
	require(t, local.commitDailyPublication(t.Context(), schedule, slot, result))
	assertEqual(t, len(dailyList(t, local, owner)), 0)
	_, err = local.ChangeDailySchedule(t.Context(), DailyScheduleChange{Action: DailyScheduleDisable, ProjectID: owner})
	require(t, err)
	now = now.Add(-time.Hour)
	require(t, local.commitDailyPublication(t.Context(), schedule, slot, result))
	assertEqual(t, len(dailyList(t, local, owner)), 0)
	dailyEnable(t, local, owner)
	dailySet(t, local, owner, "Asia/Tokyo", "09:00")
	require(t, local.commitDailyPublication(t.Context(), schedule, slot, result))
	assertEqual(t, len(dailyList(t, local, owner)), 0)
}

func TestDailyScheduleLagAndCorruptionNeverPublish(t *testing.T) {
	db := openFixture(t, filepath.Join(t.TempDir(), "lag.db"))
	now := dailyTestTime(t, "2026-01-01T20:00:00Z")
	local := NewLocal(db, func() time.Time { return now })
	owner := projectID(1)
	createProject(t, local, owner)
	createTask(t, local, owner)
	dailySet(t, local, owner, "UTC", "08:00")
	dailyEnable(t, local, owner)
	now = dailyTestTime(t, "2026-01-02T08:00:00Z")
	events := make([]store.NewEvent, metricBatchSize*metricPasses*2+1)
	for i := range events {
		events[i] = store.NewEvent{Namespace: "unrelated", Data: []byte("fixture")}
	}
	require(t, db.Write(nil, events))
	q := DailyReportQuery{ProjectID: owner, Timezone: "UTC"}
	lag, err := local.QueryDailyReport(t.Context(), q, flow.Default())
	require(t, err)
	if !lag.Valid() || !lag.CompleteDay || lag.Metrics.CaughtUp || lag.Metrics.MetricsValues != nil ||
		!strings.Contains(FormatDailyReport(lag), "catching up") || strings.Contains(FormatDailyReport(lag), "delivered") {
		t.Fatalf("calendar completion mislabeled lagging metric values: %+v", lag)
	}
	dailyTick(t, local)
	assertEqual(t, len(dailyList(t, local, owner)), 0)
	dailyTick(t, local)
	assertEqual(t, len(dailyList(t, local, owner)), 1)

	now = now.AddDate(0, 0, 1)
	change := store.Change{Namespace: metricNamespace(owner), Key: versionKey(1), Value: []byte("corrupt")}
	require(t, db.Write([]store.Change{change}, events[:1]))
	result, err := local.QueryDailyReport(t.Context(), q, flow.Default())
	assertError(t, err, store.ErrCorrupt)
	assertEqual(t, result, DailyReport{})
	_, err = local.TickDailyReports(t.Context(), "", defaultReportFlow)
	assertError(t, err, store.ErrCorrupt)
	assertEqual(t, len(dailyList(t, local, owner)), 1)
}

func TestDailyReportRealMetricsBudgetReturnsNoValues(t *testing.T) {
	db := openFixture(t, filepath.Join(t.TempDir(), "budget.db"))
	now := dailyTestTime(t, "2026-01-01T20:00:00Z")
	local := NewLocal(db, func() time.Time { return now })
	owner := projectID(1)
	createProject(t, local, owner)
	dailySet(t, local, owner, "UTC", "08:00")
	dailyEnable(t, local, owner)
	payload, err := json.Marshal(metricFact{Workflow: &metricWorkflow{
		Task: taskID(1), Kind: "task.created", At: now, Position: PhaseBacklog, Status: StatusQueued,
	}})
	require(t, err)
	payload = append(payload, strings.Repeat(" ", 4<<20)...)
	var records []store.Change
	for i := range maxMetricReplayBytes / (4 << 20) {
		records = append(records, store.Change{Namespace: metricNamespace(owner), Key: versionKey(uint64(i + 500)), Value: payload})
	}
	require(t, db.Write(records, []store.NewEvent{{Namespace: "fixture", Data: []byte("budget")}}))
	now = dailyTestTime(t, "2026-01-02T08:00:00Z")
	result, err := local.QueryDailyReport(t.Context(), DailyReportQuery{ProjectID: owner, Timezone: "UTC"}, flow.Default())
	assertError(t, err, ErrMetricsEvidenceLimit)
	assertEqual(t, result, DailyReport{})
	_, err = local.TickDailyReports(t.Context(), "", defaultReportFlow)
	if !errors.Is(err, ErrMetricsEvidenceLimit) && !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("scheduled report did not preserve the bounded query failure: %v", err)
	}
	assertEqual(t, len(dailyList(t, local, owner)), 0)
}

func TestDailyWorkerPaginatesAndIsolatesBadSchedules(t *testing.T) {
	db := openFixture(t, filepath.Join(t.TempDir(), "pages.db"))
	now := dailyTestTime(t, "2026-01-01T20:00:00Z")
	local := NewLocal(db, func() time.Time { return now })
	for i := 1; i <= dailyPageSize+1; i++ {
		owner := projectID(i)
		createProject(t, local, owner)
		dailySet(t, local, owner, "UTC", "08:00")
		dailyEnable(t, local, owner)
	}
	change := store.Change{Namespace: dailySchedules, Key: string(projectID(1)), Value: []byte("not JSON")}
	require(t, db.Write([]store.Change{change}, []store.NewEvent{{Namespace: "fixture"}}))
	now = dailyTestTime(t, "2026-01-02T08:00:00Z")
	next, err := local.TickDailyReports(t.Context(), "", defaultReportFlow)
	assertError(t, err, store.ErrCorrupt)
	assertEqual(t, next, projectID(dailyPageSize))
	assertEqual(t, len(dailyList(t, local, projectID(2))), 1)
	assertEqual(t, len(dailyList(t, local, projectID(dailyPageSize+1))), 0)
	last, err := local.TickDailyReports(t.Context(), next, defaultReportFlow)
	require(t, err)
	assertEqual(t, last, project.ID(""))
	assertEqual(t, len(dailyList(t, local, projectID(dailyPageSize+1))), 1)
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	failed, err := local.TickDailyReports(cancelled, next, defaultReportFlow)
	assertError(t, err, context.Canceled)
	assertEqual(t, failed, next)
}

func dailyRaw(t *testing.T, db *store.Store, ns, key string, value any) {
	t.Helper()
	var raw []byte
	if value != nil {
		var err error
		raw, err = json.Marshal(value)
		require(t, err)
	}
	require(t, db.Write([]store.Change{{Namespace: ns, Key: key, Value: raw, Delete: value == nil}}, []store.NewEvent{{Namespace: "fixture"}}))
}

func TestDailyScheduleRejectsMalformedInputsAndStoreFailures(t *testing.T) {
	db := openFixture(t, filepath.Join(t.TempDir(), "invalid.db"))
	now := fixtureTime
	local := NewLocal(db, func() time.Time { return now })
	owner := projectID(1)
	createProject(t, local, owner)
	absent, err := local.GetDailySchedule(owner)
	require(t, err)
	assertEqual(t, absent.Valid(), true)
	assertEqual(t, absent, DailySchedule{ProjectID: owner})
	assertEqual(t, (DailySchedule{}).Valid(), false)
	for _, input := range []DailyScheduleChange{
		{ProjectID: "bad", Action: DailyScheduleEnable},
		{ProjectID: owner, Action: "unknown"},
		{ProjectID: owner, Action: DailyScheduleEnable, LocalTime: "10:00"},
		{ProjectID: owner, Action: DailyScheduleSet, LocalTime: "9:00", Timezone: "UTC"},
		{ProjectID: owner, Action: DailyScheduleSet, LocalTime: "24:00", Timezone: "UTC"},
		{ProjectID: owner, Action: DailyScheduleSet, LocalTime: "10:00", Timezone: "Local"},
		{ProjectID: owner, Action: DailyScheduleSet, LocalTime: "10:00", Timezone: "unknown/no"},
	} {
		_, err := local.ChangeDailySchedule(t.Context(), input)
		assertError(t, err, ErrInvalid)
	}
	_, err = local.ChangeDailySchedule(t.Context(), DailyScheduleChange{ProjectID: owner, Action: DailyScheduleEnable})
	assertError(t, err, ErrNotFound)
	_, err = local.ChangeDailySchedule(t.Context(), DailyScheduleChange{ProjectID: projectID(2), Action: DailyScheduleEnable})
	assertError(t, err, ErrNotFound)
	for _, zone := range []string{"", "Local", "/UTC", "../UTC", "No/Fixture_Zone", strings.Repeat("A", 129)} {
		_, err = local.QueryDailyReport(t.Context(), DailyReportQuery{ProjectID: owner, Timezone: zone}, flow.Default())
		assertError(t, err, ErrInvalid)
	}
	_, err = local.QueryDailyReport(t.Context(), DailyReportQuery{ProjectID: projectID(2)}, flow.Default())
	assertError(t, err, ErrNotFound)
	_, err = local.QueryDailyReport(t.Context(), DailyReportQuery{ProjectID: projectID(2), Timezone: "UTC"}, flow.Default())
	assertError(t, err, ErrNotFound)

	first := dailySet(t, local, owner, "UTC", "07:00")
	assertEqual(t, dailySet(t, local, owner, "UTC", "07:00"), first)
	now = time.Time{}
	_, err = local.ChangeDailySchedule(t.Context(), DailyScheduleChange{ProjectID: owner, Action: DailyScheduleEnable})
	assertError(t, err, ErrInvalid)
	still, err := local.GetDailySchedule(owner)
	require(t, err)
	assertEqual(t, still, first)
	now = fixtureTime.Add(-time.Hour)
	enabled := dailyEnable(t, local, owner)
	assertEqual(t, enabled.EffectiveAt, first.EffectiveAt)
	full := enabled
	full.Version = math.MaxUint64
	dailyRaw(t, db, dailySchedules, string(owner), full)
	_, err = local.ChangeDailySchedule(t.Context(), DailyScheduleChange{ProjectID: owner, Action: DailyScheduleDisable})
	assertError(t, err, ErrConflict)
	dailyRaw(t, db, dailySchedules, string(owner), still.ProjectID)
	_, err = local.ChangeDailySchedule(t.Context(), DailyScheduleChange{ProjectID: owner, Action: DailyScheduleDisable})
	assertError(t, err, store.ErrCorrupt)
	_, err = readDailySchedule(db, "")
	assertError(t, err, store.ErrInvalid)
	require(t, db.Close())
	_, err = local.TickDailyReports(t.Context(), "", defaultReportFlow)
	assertError(t, err, store.ErrClosed)
}

func TestDailyPublicationRejectsCorruptLinkAndRollsBackConflicts(t *testing.T) {
	db := openFixture(t, filepath.Join(t.TempDir(), "atomic.db"))
	now := dailyTestTime(t, "2026-01-01T20:00:00Z")
	local := NewLocal(db, func() time.Time { return now })
	owner := projectID(1)
	createProject(t, local, owner)
	other := projectID(2)
	createProject(t, local, other)
	dailySet(t, local, owner, "UTC", "08:00")
	schedule := dailyEnable(t, local, owner)
	now = dailyTestTime(t, "2026-01-02T08:00:00Z")
	slot, err := schedule.dueSlot(now)
	require(t, err)
	result, err := local.dailyMetrics(t.Context(), owner, schedule.Timezone, slot.date, slot.interval, now, flow.Default())
	require(t, err)
	id := dailyReportID(owner, result.Date)
	assertEqual(t, (DailyReport{}).Valid(), false)
	_, err = local.GetPublishedDailyReport("invalid", id)
	assertError(t, err, ErrInvalid)
	_, err = local.GetPublishedDailyReport(projectID(3), id)
	assertError(t, err, ErrNotFound)
	_, err = local.GetPublishedDailyReport(other, id)
	assertError(t, err, ErrNotFound)
	_, err = local.GetPublishedDailyReport(owner, id)
	assertError(t, err, ErrNotFound)

	malformedResult := result
	malformedResult.Timezone = ""
	assertError(t, local.commitDailyPublication(t.Context(), schedule, slot, malformedResult), ErrInvalid)
	result.Metrics.Phases[0].StatusSeconds[StatusQueued] = math.NaN()
	err = local.commitDailyPublication(t.Context(), schedule, slot, result)
	if err == nil {
		t.Fatal("committed an unencodable metric")
	}
	result.Metrics.Phases[0].StatusSeconds[StatusQueued] = 0

	dailyRaw(t, db, dailySchedules, string(owner), "malformed schedule")
	assertError(t, local.commitDailyPublication(t.Context(), schedule, slot, result), store.ErrCorrupt)
	dailyRaw(t, db, dailySchedules, string(owner), schedule)
	ownerRecord, err := local.GetProject(owner)
	require(t, err)
	dailyRaw(t, db, projectNamespace, string(owner), nil)
	assertError(t, local.commitDailyPublication(t.Context(), schedule, slot, result), ErrNotFound)
	dailyRaw(t, db, projectNamespace, string(owner), ownerRecord)

	occupied := InboxEntry{
		ID: id, ProjectID: owner, Revision: 1, CreatedAt: now, UpdatedAt: now,
		InboxDraft: InboxDraft{Kind: InboxNotification, Message: "Existing manual notice", Provenance: Provenance{Source: SourceUnknown}},
	}
	dailyRaw(t, db, inboxNamespace(owner), string(id), occupied)
	assertError(t, local.commitDailyPublication(t.Context(), schedule, slot, result), ErrConflict)
	assertEqual(t, dailyList(t, local, owner)[0], occupied)
	unchanged, err := local.GetDailySchedule(owner)
	require(t, err)
	assertEqual(t, unchanged, schedule)
	_, err = local.GetPublishedDailyReport(owner, id)
	assertError(t, err, ErrNotFound)
	dailyRaw(t, db, inboxNamespace(owner), string(id), nil)
	require(t, local.commitDailyPublication(t.Context(), schedule, slot, result))
	snapshot, err := local.GetPublishedDailyReport(owner, id)
	require(t, err)
	notice := dailyList(t, local, owner)[0]
	assertEqual(t, notice.ID, id)

	dailyRaw(t, db, dailyPublicationNamespace(other), string(id), snapshot)
	_, err = local.GetPublishedDailyReport(other, id)
	assertError(t, err, store.ErrCorrupt)
	dailyRaw(t, db, inboxNamespace(owner), string(id), occupied)
	_, err = local.GetPublishedDailyReport(owner, id)
	assertError(t, err, store.ErrCorrupt)
	dailyRaw(t, db, inboxNamespace(owner), string(id), nil)
	_, err = local.GetPublishedDailyReport(owner, id)
	assertError(t, err, store.ErrCorrupt)
}

func TestDailyPublishedWideFlowKeepsFullSnapshot(t *testing.T) {
	local, db := backendFixture(t)
	owner := projectID(1)
	createProject(t, local, owner)
	clock := fixtureTime
	local = NewLocal(db, func() time.Time { return clock })
	dailySet(t, local, owner, "UTC", "08:00")
	schedule := dailyEnable(t, local, owner)
	clock = clock.AddDate(0, 0, 1)
	slot, err := schedule.dueSlot(clock)
	require(t, err)
	values := &MetricsValues{}
	for i := range 32 {
		name := Phase(fmt.Sprintf("long-phase-name-for-the-flow-%03d", i))
		times := make(map[Status]float64)
		for _, status := range metricStatuses {
			times[status] = 864000
		}
		values.Phases = append(values.Phases, PhaseMetrics{Phase: name, Seconds: 864000 * float64(len(times)),
			StatusSeconds: times, Throughput: 10000, QueuedAtEnd: 10000, AutopilotRuns: 10000, AutopilotFailures: 10000})
	}
	values.DonePhase = values.Phases[len(values.Phases)-1].Phase
	report := DailyReport{ProjectID: owner, Date: slot.date.Format(time.DateOnly), Timezone: "UTC",
		DayStart: slot.interval.from, DayEnd: slot.interval.to, CompleteDay: true,
		Metrics: &MetricsReport{MetricsQuery: MetricsQuery{ProjectID: owner, From: slot.interval.from, To: slot.interval.to},
			AsOf: clock, CaughtUp: true, MetricsValues: values}}
	if len(FormatDailyReport(report)) <= inboxMessageLimit {
		t.Fatal("fixture does not exercise the bounded inbox notice")
	}
	require(t, local.commitDailyPublication(t.Context(), schedule, slot, report))
	items := dailyList(t, local, owner)
	assertEqual(t, len(items), 1)
	assertEqual(t, items[0].Message, "Daily report for "+report.Date+" (UTC) is ready.")
	snapshot, err := local.GetPublishedDailyReport(owner, items[0].ID)
	require(t, err)
	assertEqual(t, snapshot.Metrics.Phases, values.Phases)
}
