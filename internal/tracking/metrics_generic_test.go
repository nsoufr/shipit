package tracking

import (
	"context"
	json "encoding/json/v2"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/flow"
	"github.com/contribyard/shipit/internal/harness"
	"github.com/contribyard/shipit/internal/store"
)

func TestMetricsCustomFlowSharedAcrossWindows(t *testing.T) {
	db := openFixture(t, filepath.Join(t.TempDir(), "flow.db"))
	now := fixtureTime
	local := NewLocal(db, func() time.Time { return now })
	owner := projectID(1)
	createProject(t, local, owner)
	def := flow.Definition{Phases: []flow.Phase{{Name: "screen"}, {Name: "verify"}, {Name: "archive"}}, Done: "verify"}
	view := FlowView{ProjectID: owner, Source: "user", Definition: def}
	task, err := local.CreateFlowTask(view, NewTask{Title: "Audited card"})
	require(t, err)
	move := func(after time.Duration, phase Phase, status Status) {
		t.Helper()
		now = fixtureTime.Add(after)
		receipt, err := local.UpdateCard(view, task.ID, task.Revision, CardUpdate{Phase: phase, Status: status, Actor: "fixture"}, false)
		require(t, err)
		task = receipt.Task
	}
	move(time.Hour, "screen", StatusRunning)
	move(2*time.Hour, "verify", StatusQueued)
	move(3*time.Hour, "screen", StatusBlocked)
	move(4*time.Hour, "verify", StatusComplete)
	move(5*time.Hour, "archive", StatusWaitingForUser)
	now = fixtureTime.Add(6 * time.Hour)
	q := MetricsQuery{ProjectID: owner, From: fixtureTime.Add(time.Hour), To: now}
	metrics, err := local.QueryMetricsWithFlow(t.Context(), q, def)
	require(t, err)
	assertEqual(t, metrics.DonePhase, Phase("verify"))
	assertEqual(t, metrics.LeadTime, DurationMetrics{Samples: 1, TotalSeconds: 7200})
	assertEqual(t, metrics.Phases[0].Throughput, uint64(2))
	assertEqual(t, metrics.Phases[0].Seconds, 7200.0)
	assertEqual(t, metrics.Phases[0].StatusSeconds[StatusQueued], 0.0)
	assertEqual(t, metrics.Phases[0].StatusSeconds[StatusRunning], 3600.0)
	assertEqual(t, metrics.Phases[0].StatusSeconds[StatusBlocked], 3600.0)
	assertEqual(t, metrics.Phases[1].Throughput, uint64(2))
	assertEqual(t, metrics.Phases[1].StatusSeconds[StatusComplete], 3600.0)
	assertEqual(t, metrics.Phases[2].StatusSeconds[StatusWaitingForUser], 3600.0)
	assertEqual(t, metrics.Phases[2].QueuedAtEnd, uint64(0))

	daily, err := local.QueryDailyReport(t.Context(), DailyReportQuery{ProjectID: owner, Timezone: "UTC", Date: now.Format(time.DateOnly)}, def)
	require(t, err)
	direct, err := local.QueryMetricsWithFlow(t.Context(), daily.Metrics.MetricsQuery, def)
	require(t, err)
	assertEqual(t, daily.Metrics.MetricsValues, direct.MetricsValues)
	board, err := local.OverviewWithFlow(t.Context(), OverviewRequest{ProjectID: owner, Phase: "overview"}, def)
	require(t, err)
	boardMetrics, err := local.QueryMetricsWithFlow(t.Context(), board.Metrics.MetricsQuery, def)
	require(t, err)
	assertEqual(t, board.Metrics.MetricsValues, boardMetrics.MetricsValues)
}

func TestMetricsDropsUnknownIntervalsAndOrigin(t *testing.T) {
	local, db := backendFixture(t)
	owner := projectID(1)
	createProject(t, local, owner)
	def := flow.Definition{Phases: []flow.Phase{{Name: "review"}, {Name: "landed"}}, Done: "landed"}
	now := fixtureTime.Add(time.Hour)
	local = NewLocal(db, func() time.Time { return now })
	makeFact := func(id int, kind string, minute int, before, phase Phase, prior, status Status) {
		t.Helper()
		e := AuditEvent{Kind: kind, At: fixtureTime.Add(time.Duration(minute) * time.Minute), TaskID: taskID(id), ProjectID: owner,
			PreviousPhase: before, PreviousStatus: prior, Phase: phase, Status: status}
		require(t, commitTracking(db, nil, nil, e))
	}
	makeFact(1, "task.todoist_intake", 0, "", "review", "", StatusQueued)
	makeFact(1, CardMoved, 10, "review", "landed", StatusQueued, StatusComplete)
	makeFact(2, "task.created", 0, "", "review", "", StatusQueued)
	makeFact(2, CardMoved, 20, "review", "landed", StatusRunning, StatusComplete) // prior transition is missing
	makeFact(3, "task.created", 20, "", "review", "", StatusQueued)
	makeFact(3, CardMoved, 10, "review", "landed", StatusQueued, StatusComplete) // backwards clock
	makeFact(4, "task.created", 5, "", "obsolete", "", StatusQueued)
	makeFact(4, CardMoved, 60, "obsolete", "landed", StatusQueued, StatusComplete) // excluded end
	result, err := local.QueryMetricsWithFlow(t.Context(), MetricsQuery{ProjectID: owner, From: fixtureTime, To: now}, def)
	require(t, err)
	assertEqual(t, result.HistoryGaps, uint64(2))
	assertEqual(t, result.ImportedTasks, uint64(1))
	assertEqual(t, result.LeadTime, DurationMetrics{Unknown: 2})
	assertEqual(t, result.Phases[0].Seconds, 600.0)
	assertEqual(t, result.Phases[0].QueuedAtEnd, uint64(0))
	assertEqual(t, result.Phases[0].Throughput, uint64(1))
	assertEqual(t, result.Phases[1].Seconds, 5400.0)
}

func TestMetricsAutopilotAttemptCohortsAndReports(t *testing.T) {
	db := openFixture(t, filepath.Join(t.TempDir(), "runs.db"))
	now := fixtureTime
	local := NewLocal(db, func() time.Time { return now })
	owner := projectID(1)
	enableReservations(t, local, owner)
	def := flow.Definition{Done: "done", Phases: []flow.Phase{
		{Name: "intake", Skills: map[string]string{"inspect": "SKILL.md"},
			Autopilot: &flow.Autopilot{Skill: "inspect", Harness: "codex", Script: "fixture", Default: "on"}},
		{Name: "done"},
	}}
	view, err := local.ObserveAutopilots(t.Context(), FlowView{ProjectID: owner, Source: "user", Definition: def}, "", 0)
	require(t, err)
	for i, outcome := range []string{"cardless", "moved", "reported failure", "missing report", "process failure", "outstanding"} {
		now = fixtureTime.Add(time.Duration(i) * 10 * time.Minute)
		var card Task
		if outcome != "cardless" {
			card, err = local.CreateFlowTask(view, NewTask{Title: outcome})
			require(t, err)
		}
		claim, _, err := local.ReserveScriptRun(view, "intake", card.ID)
		require(t, err)
		run, resources := readyHarnessRun(t, local, claim)
		run, grant, err := local.RecordHarnessLaunch(owner, run.ID, run.Revision, resources.Revision, "codex", nil)
		require(t, err)
		now = now.Add(time.Minute)
		if outcome == "outstanding" {
			break
		}
		if outcome == "moved" || outcome == "reported failure" {
			status := StatusComplete
			if outcome == "reported failure" {
				status = StatusFailed
			}
			_, err := local.UpdateCard(view, card.ID, run.TaskRevision+1,
				CardUpdate{Phase: "done", Status: status, Actor: "fixture", Summary: outcome, RunID: run.ID}, true)
			require(t, err)
		}
		exit := 0
		completion := HarnessCompletion{Outcome: HarnessSucceeded, ExitCode: &exit,
			Observations: []harness.EventKind{harness.EventResult},
			Result:       &harness.Result{Status: harness.ResultSuccess, Continuation: harness.Continuation{SessionID: runFixtureConversation}},
			Stdout:       HarnessOutput{Unavailable: true}, Stderr: HarnessOutput{Unavailable: true}}
		if outcome == "process failure" {
			exit = 1
			completion.Outcome, completion.Result, completion.Observations = HarnessExitFailed, nil, nil
		}
		now = now.Add(time.Minute)
		_, err = local.FinishHarnessExecution(grant, completion)
		require(t, err)
		_, err = local.FinishHarnessExecution(grant, completion)
		require(t, err)
		removing, err := local.AdvanceRunResources(owner, run.ID, resources.Revision, ResourcesRemoving, resources.Worktree)
		require(t, err)
		_, err = local.AdvanceRunResources(owner, run.ID, removing.Revision, ResourcesReleased, resources.Worktree)
		require(t, err)
	}
	window := MetricsQuery{ProjectID: owner, From: fixtureTime, To: now}
	result, err := local.QueryMetricsWithFlow(t.Context(), window, def)
	require(t, err)
	assertEqual(t, result.Phases[0].AutopilotRuns, uint64(6))
	assertEqual(t, result.Phases[0].AutopilotFailures, uint64(3))
	assertEqual(t, result.Phases[1].AutopilotFailures, uint64(0))
	window.From, window.To = fixtureTime.Add(22*time.Minute), fixtureTime.Add(23*time.Minute)
	result, err = local.QueryMetricsWithFlow(t.Context(), window, def)
	require(t, err)
	assertEqual(t, result.Phases[0].AutopilotRuns, uint64(0))
	assertEqual(t, result.Phases[0].AutopilotFailures, uint64(1))

	// The marker is necessary to distinguish a successful process from a missing report.
	runs, err := local.ListRuns(owner, PageRequest{})
	require(t, err)
	var marked Run
	for _, run := range runs.Items {
		if run.LaunchIntentAt == fixtureTime.Add(20*time.Minute) {
			marked = run
		}
	}
	if !marked.ID.Valid() {
		t.Fatal("missing launched fixture")
	}
	require(t, db.ReadRecords(func(view store.RecordView) error {
		budget := metricReplayBudget{rows: 1, bytes: 1 << 20}
		replay := newMetricReplay(window, def)
		assertError(t, replay.countRun(view, marked, &budget), ErrMetricsEvidenceLimit)
		return nil
	}))
	replaceEligibilityRow(t, db, cardRunNamespace(owner, marked.TaskID), string(marked.ID), nil)
	result, err = local.QueryMetricsWithFlow(t.Context(), window, def)
	assertError(t, err, store.ErrCorrupt)
	assertEqual(t, result.MetricsValues, (*MetricsValues)(nil))
}

func TestMetricsLegacyPublicationAndFactsStayReadable(t *testing.T) {
	db := openFixture(t, filepath.Join(t.TempDir(), "history.db"))
	date := fixtureTime.Truncate(24 * time.Hour)
	now := date.Add(25 * time.Hour)
	local := NewLocal(db, func() time.Time { return now })
	owner := projectID(1)
	createProject(t, local, owner)
	day := date.Format(time.DateOnly)
	id := dailyReportID(owner, day)
	seconds := func(v float64) *float64 { return &v }
	legacy := PublishedDailyReport{
		DailyReport: DailyReport{ProjectID: owner, Date: day, Timezone: "UTC", DayStart: date, DayEnd: date.Add(24 * time.Hour), CompleteDay: true,
			Metrics: &MetricsReport{MetricsQuery: MetricsQuery{ProjectID: owner, From: date, To: date.Add(24 * time.Hour)},
				AsOf: now, CaughtUp: true, MetricsValues: &MetricsValues{HistoricalMetrics: &HistoricalMetrics{
					Implementation: FlowMetrics{Delivered: 1, QueueSeconds: 83},
					Throughput: &ThroughputReport{Implementation: ThroughputMetrics{
						ReadyToPROpen: IntervalMetrics{Samples: 1, AvgSeconds: seconds(52), P75Seconds: seconds(180),
							P90Seconds: seconds(3720), P95Seconds: seconds(90000)},
					}},
				}}}},
		InboxID: id, ScheduleVersion: 1, LocalTime: "01:00", ScheduledAt: now, PublishedAt: now,
	}
	raw, err := json.Marshal(legacy)
	require(t, err)
	item := InboxEntry{ID: id, ProjectID: owner, Revision: 1, CreatedAt: now, UpdatedAt: now,
		InboxDraft: InboxDraft{Kind: InboxNotification, Message: "Historical report", Provenance: dailyReportProvenance(id)}}
	notice, event, err := inboxWrite(item, "inbox.created")
	require(t, err)
	oldFact := store.Change{Namespace: "metrics.facts." + string(owner), Key: versionKey(1),
		Value: []byte(`{"delivery":{"deployment_id":"retained"}}`)}
	require(t, db.WriteIf(nil, []store.Change{notice, oldFact, {Namespace: dailyPublicationNamespace(owner), Key: string(id), Value: raw}},
		[]store.NewEvent{event}))

	got, err := local.GetPublishedDailyReport(owner, id)
	require(t, err)
	roundTrip, err := json.Marshal(got)
	require(t, err)
	assertEqual(t, string(roundTrip), string(raw))
	for _, want := range []string{"1 delivered", "Queue 83.000s", "Ready to build → PR open", "avg 52s, p75 3m, p90 1h02m, p95 1d01h, p99 —"} {
		if !strings.Contains(FormatDailyReport(got.DailyReport), want) {
			t.Fatalf("legacy report does not retain %q", want)
		}
	}
	report, err := local.QueryDailyReport(t.Context(), DailyReportQuery{ProjectID: owner, Date: day, Timezone: "UTC"}, flow.Default())
	require(t, err)
	assertEqual(t, report.Metrics.HistoricalMetrics, (*HistoricalMetrics)(nil))
	assertEqual(t, report.Metrics.DonePhase, PhaseShip)
	retained, err := db.Get(oldFact.Namespace, oldFact.Key)
	require(t, err)
	assertEqual(t, string(retained), string(oldFact.Value))
}

func TestMetricsDurationDoesNotInventEndpoints(t *testing.T) {
	var timing DurationMetrics
	timing.record(time.Time{}, fixtureTime)
	timing.record(fixtureTime, time.Time{})
	timing.record(fixtureTime.Add(time.Minute), fixtureTime)
	timing.record(fixtureTime, fixtureTime)
	assertEqual(t, timing, DurationMetrics{Samples: 1, Unknown: 3})

}

func TestMetricsRunReplayDoesNotReturnValuesOnDamageOrCancellation(t *testing.T) {
	local, db := backendFixture(t)
	owner := projectID(1)
	enableReservations(t, local, owner)
	def := flow.Definition{Done: "intake", Phases: []flow.Phase{
		{Name: "intake", Skills: map[string]string{"inspect": "SKILL.md"},
			Autopilot: &flow.Autopilot{Skill: "inspect", Harness: "codex", Script: "fixture", Default: "on"}},
	}}
	view, err := local.ObserveAutopilots(t.Context(), FlowView{ProjectID: owner, Source: "user", Definition: def}, "", 0)
	require(t, err)
	claim, _, err := local.ReserveScriptRun(view, "intake", "")
	require(t, err)
	run, bundle := readyHarnessRun(t, local, claim)
	intended, _, err := local.RecordHarnessLaunch(owner, run.ID, run.Revision, bundle.Revision, "codex", nil)
	require(t, err)
	window := MetricsQuery{ProjectID: owner, From: fixtureTime, To: fixtureTime.Add(time.Hour)}
	replay := newMetricReplay(window, def)
	require(t, db.ReadRecords(func(view store.RecordView) error {
		budget := metricReplayBudget{rows: 1, bytes: 1 << 20}
		assertError(t, replay.readRuns(t.Context(), view, &budget), ErrMetricsEvidenceLimit)
		assertError(t, replay.readRuns(&metricsCancelAfter{Context: t.Context(), checks: 1}, view, &budget), context.Canceled)
		return nil
	}))
	row, err := readHarnessRow(db, owner, intended.ID)
	require(t, err)
	damage := func(row HarnessExecution) error {
		t.Helper()
		change, event, err := harnessWrite(row)
		require(t, err)
		require(t, db.WriteIf(nil, []store.Change{change}, []store.NewEvent{event}))
		report, err := NewLocal(db, func() time.Time { return window.To }).QueryMetricsWithFlow(t.Context(), window, def)
		assertEqual(t, report.MetricsValues, (*MetricsValues)(nil))
		return err
	}
	wrong := row
	wrong.IntendedAt = row.IntendedAt.Add(time.Second)
	assertError(t, damage(wrong), store.ErrCorrupt)
	row.Completion = &HarnessCompletion{Outcome: HarnessSucceeded}
	assertError(t, damage(row), store.ErrCorrupt)
	replaceEligibilityRow(t, db, harnessNamespace(owner), string(run.ID), nil)
	report, err := NewLocal(db, func() time.Time { return window.To }).QueryMetricsWithFlow(t.Context(), window, def)
	assertError(t, err, store.ErrCorrupt)
	assertEqual(t, report.MetricsValues, (*MetricsValues)(nil))
	replaceEligibilityRow(t, db, runNamespace(owner), string(run.ID), []byte("{}"))
	report, err = NewLocal(db, func() time.Time { return window.To }).QueryMetricsWithFlow(t.Context(), window, def)
	assertError(t, err, store.ErrCorrupt)
	assertEqual(t, report.MetricsValues, (*MetricsValues)(nil))
	require(t, db.ReadRecords(func(view store.RecordView) error {
		budget := metricReplayBudget{rows: 0, bytes: 1 << 20}
		assertError(t, replay.readRuns(t.Context(), view, &budget), ErrMetricsEvidenceLimit)
		return nil
	}))
}

func TestMetricsRejectsCorruptAcceptedFlow(t *testing.T) {
	local, db := backendFixture(t)
	owner := projectID(1)
	createProject(t, local, owner)
	replaceEligibilityRow(t, db, flowNamespace, string(owner), []byte("{}"))
	got, err := local.QueryMetrics(t.Context(), MetricsQuery{ProjectID: owner, From: fixtureTime.Add(-time.Hour), To: fixtureTime})
	assertError(t, err, store.ErrCorrupt)
	assertEqual(t, got.MetricsValues, (*MetricsValues)(nil))
}
