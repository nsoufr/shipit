package tracking

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	json "encoding/json/v2"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/scm"
	"github.com/contribyard/shipit/internal/scm/publication"
	"github.com/contribyard/shipit/internal/store"
)

const throughputCommonDir = "/fixture/throughput.git"

var throughputRepo = scm.Repository{Owner: "example", Name: "project", ID: 22}

type throughputFixture struct {
	local     *Local
	db        *store.Store
	artifacts *Artifacts
	owner     project.ID
	now       time.Time
	runs      int
}

func newThroughputFixture(t *testing.T) *throughputFixture {
	t.Helper()
	digest := sha256.Sum256([]byte(throughputCommonDir))
	f := &throughputFixture{owner: project.ID(hex.EncodeToString(digest[:])), now: fixtureTime}
	f.db = openFixture(t, filepath.Join(t.TempDir(), "throughput.db"))
	f.local = NewLocal(f.db, func() time.Time { return f.now })
	createProject(t, f.local, f.owner)
	var err error
	f.artifacts, err = OpenArtifacts(f.local, t.TempDir())
	require(t, err)
	return f
}

func hours(h float64) time.Time { return fixtureTime.Add(time.Duration(h * float64(time.Hour))) }

// built creates a task whose audited history first enters Build at the
// given time, through the release decision.
func (f *throughputFixture) built(t *testing.T, at time.Time) Task {
	t.Helper()
	f.now = at
	task := createTask(t, f.local, f.owner)
	for _, step := range []WorkflowStep{QueueShaping, StartShaping, AwaitShapingDecision} {
		task = advance(t, f.local, task, step, task.PR)
	}
	task, _ = decide(t, f.local, task, Release, planArtifact(t, f.artifacts, task))
	assertEqual(t, task.Phase, PhaseBuild)
	return task
}

// buildRow is a ready Build run of the task: a new draft for PR number, or a
// repair of the prior PR when prior is set.
func (f *throughputFixture) buildRow(task TaskID, number int, recorded time.Time, prior bool) Build {
	f.runs++
	run := RunID(fmt.Sprintf("run_%032x", f.runs))
	head := strings.Repeat("d", 40)
	row := Build{BuildSpec: BuildSpec{Route: config.Route{Harness: config.Codex, Model: "exact"},
		Repository: ProjectRepository{ProjectID: f.owner, CommonDir: throughputCommonDir},
		Source:     strings.Repeat("a", 40), GraphRevision: string(f.owner), BaseSHA: strings.Repeat("a", 40),
		SCM: config.BuildSCM{Repository: throughputRepo, BaseBranch: "main", AuthorID: 31, TokenEnv: "SHIPIT_BUILD_TOKEN_FIXTURE"}},
		ProjectID: f.owner, RunID: run, TaskID: task, Branch: "shipit/" + string(run),
		Candidate:      BuildCandidate{Head: head, Tree: strings.Repeat("b", 40), Report: InboxArtifactRef{ID: ArtifactID(fmt.Sprintf("%032x", 1)), Version: 1}},
		BranchObserved: true, BranchHead: head, Outcome: BuildReady, PublicationRecordedAt: recorded}
	if prior {
		row.Prior = BuildPull{Number: number, ID: int64(1000 + number), Branch: "shipit/prior", Head: strings.Repeat("c", 40)}
		row.Branch = row.Prior.Branch
	} else {
		row.DraftFenced = true
		row.Publication = publication.Result{ID: string(run), Status: publication.Confirmed}
	}
	row.CurrentPull = BuildPull{Number: number, ID: int64(1000 + number), Branch: row.Branch, Head: head}
	return row
}

func (f *throughputFixture) write(t *testing.T, namespace string, value any) {
	t.Helper()
	raw, err := json.Marshal(value)
	require(t, err)
	require(t, f.db.WriteIf(nil, nil, []store.NewEvent{{Namespace: namespace, Data: raw}}))
}

// publish records a ready Build run's own draft receipt at its recorded time.
// A zero time is a receipt recorded before Task 47.
func (f *throughputFixture) publish(t *testing.T, task TaskID, number int, recorded time.Time) {
	t.Helper()
	f.write(t, buildNamespace, f.buildRow(task, number, recorded, false))
}

// merge records the task's terminal GitHub observation. A zero merged time
// means GitHub supplied no merged_at.
func (f *throughputFixture) merge(t *testing.T, task TaskID, number int, merged, observed time.Time) {
	t.Helper()
	head := strings.Repeat("d", 40)
	f.write(t, prObservationNamespace, PRObservation{ProjectID: f.owner, TaskID: task,
		Pull: scm.PullRequest{Repository: throughputRepo, Number: number}, PullID: int64(1000 + number),
		State: PRMerged, MergedHead: head, Head: head, Base: strings.Repeat("a", 40), ObservedAt: observed,
		Merge: PRMergeReceipt{Revision: strings.Repeat("e", 40), MergedAt: merged, ObservedAt: observed}})
}

func (f *throughputFixture) query(t *testing.T, from, to time.Time) ThroughputMetrics {
	t.Helper()
	f.now = hours(100)
	report, err := f.local.QueryMetrics(t.Context(), MetricsQuery{ProjectID: f.owner, From: from, To: to})
	require(t, err)
	if !report.CaughtUp || report.Throughput == nil {
		t.Fatalf("throughput missing from a complete report: %+v", report)
	}
	assertEqual(t, report.Throughput.From, from.UTC())
	assertEqual(t, report.Throughput.To, to.UTC())
	return report.Throughput.Implementation
}

func seconds(values ...float64) []*float64 {
	result := make([]*float64, len(values))
	for i := range values {
		result[i] = &values[i]
	}
	return result
}

// interval builds the expected metrics from avg, p75, p90, p95 and p99.
func interval(samples, unknown uint64, figures ...float64) IntervalMetrics {
	i := IntervalMetrics{Samples: samples, Unknown: unknown}
	if len(figures) == 5 {
		f := seconds(figures...)
		i.AvgSeconds, i.P75Seconds, i.P90Seconds, i.P95Seconds, i.P99Seconds = f[0], f[1], f[2], f[3], f[4]
	}
	return i
}

func assertInterval(t *testing.T, got, want IntervalMetrics) {
	t.Helper()
	if got.Samples != want.Samples || got.Unknown != want.Unknown {
		t.Fatalf("interval counts = %d/%d, want %d/%d", got.Samples, got.Unknown, want.Samples, want.Unknown)
	}
	pairs := [][2]*float64{{got.AvgSeconds, want.AvgSeconds}, {got.P75Seconds, want.P75Seconds},
		{got.P90Seconds, want.P90Seconds}, {got.P95Seconds, want.P95Seconds}, {got.P99Seconds, want.P99Seconds}}
	for i, pair := range pairs {
		if (pair[0] == nil) != (pair[1] == nil) || pair[0] != nil && *pair[0] != *pair[1] {
			t.Fatalf("figure %d = %v, want %v", i, describe(pair[0]), describe(pair[1]))
		}
	}
}

func describe(v *float64) string {
	if v == nil {
		return "null"
	}
	return fmt.Sprint(*v)
}

func TestThroughputReadyBuildRecordsPublicationAndMerge(t *testing.T) {
	f := newBuildLedgerFixture(t)
	owner, id := f.task.ProjectID, f.run.ID
	candidate := f.stop(t)
	require(t, f.local.FenceBuildPush(owner, id, candidate))
	require(t, f.local.FenceBuildDraft(owner, id))
	row, err := f.local.GetBuild(owner, id)
	require(t, err)
	repo := f.spec.SCM.Repository
	pull := BuildPull{Number: 41, ID: 4100, Branch: row.Branch, Head: candidate.Head}
	receipt := scm.PublicationReceipt{Pull: scm.PullRequest{Repository: repo, Number: pull.Number}, PullID: pull.ID, ObjectID: pull.ID,
		AuthorID: f.spec.SCM.AuthorID, Head: scm.PublicationRevision{Repository: repo, Branch: pull.Branch, SHA: pull.Head},
		Base: scm.PublicationRevision{Repository: repo, Branch: f.spec.SCM.BaseBranch, SHA: f.spec.BaseSHA}, Evidence: scm.CreatedPublication}
	published := fixtureTime.Add(90 * time.Minute)
	clock := published
	f.local.now = func() time.Time { return clock }
	require(t, f.local.FinishBuild(owner, id, BuildResult{Outcome: BuildReady, Pull: pull, BranchObserved: true, BranchHead: candidate.Head,
		Publication: publication.Result{ID: string(id), Status: publication.Confirmed, Receipt: receipt}}))
	row, err = f.local.GetBuild(owner, id)
	require(t, err)
	assertEqual(t, row.PublicationRecordedAt, published)
	task, err := f.local.GetTask(owner, f.task.ID)
	require(t, err)
	assertEqual(t, task.PR, pull.Revision(repo))

	subject := QAPullSubject{Pull: scm.PullRequest{Repository: repo, Number: pull.Number}, ID: pull.ID,
		Head: receipt.Head, Base: receipt.Base}
	merged := pendingPull(subject)
	merged.State, merged.Merge.Revision, merged.Merge.MergedAt = PRMerged, strings.Repeat("e", 40), published.Add(2*time.Hour)
	clock = published.Add(3 * time.Hour)
	require(t, f.local.RecordPRObservation(t.Context(), task, PRObservation{}, merged, nil))

	clock = published.Add(4 * time.Hour)
	report, err := f.local.QueryMetrics(t.Context(), MetricsQuery{ProjectID: owner, From: fixtureTime, To: clock})
	require(t, err)
	got := report.Throughput.Implementation
	open := published.Sub(fixtureTime).Seconds()
	assertInterval(t, got.ReadyToPROpen, interval(1, 0, open, open, open, open, open))
	assertInterval(t, got.PROpenToMerged.IntervalMetrics, interval(1, 0, 7200, 7200, 7200, 7200, 7200))
	assertEqual(t, got.PROpenToMerged.ProviderMergeTime, uint64(1))
	assertEqual(t, got.PROpenToMerged.ObservedMergeTime, uint64(0))
}

func TestThroughputEndpointsAndUnknownSamples(t *testing.T) {
	f := newThroughputFixture(t)
	// GitHub merged_at ends the second interval.
	provider := f.built(t, hours(0))
	f.publish(t, provider.ID, 1, hours(2))
	f.merge(t, provider.ID, 1, hours(5), hours(6))
	// Without merged_at, Shipit's first observation ends it.
	observed := f.built(t, hours(1))
	f.publish(t, observed.ID, 2, hours(2))
	f.merge(t, observed.ID, 2, time.Time{}, hours(4))
	// A merged PR without a publication receipt has neither start.
	missing := f.built(t, hours(1))
	f.merge(t, missing.ID, 3, time.Time{}, hours(3))
	// Merged before published contradicts the receipt.
	early := f.built(t, hours(1))
	f.publish(t, early.ID, 4, hours(3))
	f.merge(t, early.ID, 4, hours(2), hours(4))
	// GitHub's merge after Shipit first observed it is contradictory.
	late := f.built(t, hours(0))
	f.publish(t, late.ID, 5, hours(1))
	f.merge(t, late.ID, 5, hours(6), hours(5))
	// A published PR that has not merged contributes only its opening.
	pending := f.built(t, hours(2))
	f.publish(t, pending.ID, 6, hours(3))
	// A receipt recorded before Build entry contradicts the start.
	backdated := f.built(t, hours(4))
	f.publish(t, backdated.ID, 7, hours(3))

	got := f.query(t, fixtureTime, hours(24))
	// Opens: 2h, 1h, 2h, 1h, 1h; unknown: missing receipt and backdated.
	assertInterval(t, got.ReadyToPROpen, interval(5, 2, 7*3600.0/5, 2*3600, 2*3600, 2*3600, 2*3600))
	// Merges: 3h by merged_at, 2h by observation; unknown: missing, early, late.
	assertInterval(t, got.PROpenToMerged.IntervalMetrics, interval(2, 3, 9000, 3*3600, 3*3600, 3*3600, 3*3600))
	assertEqual(t, got.PROpenToMerged.ProviderMergeTime, uint64(3))
	assertEqual(t, got.PROpenToMerged.ObservedMergeTime, uint64(2))
}

func TestThroughputRepairAndReplacementCountOnce(t *testing.T) {
	f := newThroughputFixture(t)
	task := f.built(t, hours(0))
	f.publish(t, task.ID, 1, hours(1))
	// A replacement draft PR, then a repair run that updates it in place.
	f.publish(t, task.ID, 2, hours(3))
	f.write(t, buildNamespace, f.buildRow(task.ID, 2, time.Time{}, true))
	// A duplicate receipt of the same PR keeps its first time.
	f.publish(t, task.ID, 2, hours(4))
	pending := f.query(t, fixtureTime, hours(24))
	assertInterval(t, pending.ReadyToPROpen, interval(1, 0, 3*3600, 3*3600, 3*3600, 3*3600, 3*3600))
	assertInterval(t, pending.PROpenToMerged.IntervalMetrics, interval(0, 0))

	f.merge(t, task.ID, 2, hours(5), hours(5))
	got := f.query(t, fixtureTime, hours(24))
	assertInterval(t, got.ReadyToPROpen, interval(1, 0, 3*3600, 3*3600, 3*3600, 3*3600, 3*3600))
	assertInterval(t, got.PROpenToMerged.IntervalMetrics, interval(1, 0, 2*3600, 2*3600, 2*3600, 2*3600, 2*3600))

	// The merged PR, not the latest draft, decides which receipt counts.
	f.merge(t, task.ID, 1, hours(6), hours(6))
	first := f.query(t, fixtureTime, hours(24))
	assertInterval(t, first.ReadyToPROpen, interval(1, 0, 3600, 3600, 3600, 3600, 3600))
	assertInterval(t, first.PROpenToMerged.IntervalMetrics, interval(1, 0, 5*3600, 5*3600, 5*3600, 5*3600, 5*3600))
}

func TestThroughputReopenedTaskKeepsMergedPR(t *testing.T) {
	f := newThroughputFixture(t)
	task := f.built(t, hours(0))
	f.publish(t, task.ID, 1, hours(1))
	f.merge(t, task.ID, 1, hours(2), hours(2))
	f.now = hours(3)
	task, err := f.local.GetTask(f.owner, task.ID)
	require(t, err)
	for _, step := range []WorkflowStep{StartBuild, ReportBuildFailure} {
		task = advance(t, f.local, task, step, task.PR)
	}
	task, _ = decide(t, f.local, task, Repair, task.Plan)
	f.publish(t, task.ID, 9, hours(4))
	got := f.query(t, fixtureTime, hours(24))
	assertInterval(t, got.ReadyToPROpen, interval(1, 0, 3600, 3600, 3600, 3600, 3600))
	assertInterval(t, got.PROpenToMerged.IntervalMetrics, interval(1, 0, 3600, 3600, 3600, 3600, 3600))
}

func TestThroughputSeparatesExternalReviewsAndParents(t *testing.T) {
	f := newThroughputFixture(t)
	source := PRSource{Subject: intakeSubject(7), Context: scm.PullContext{Title: "Contribution", Body: "Scope."}}
	intake, err := f.local.IntakeExternalReview(t.Context(), f.owner, source)
	require(t, err)
	f.merge(t, intake.Task.ID, 7, hours(2), hours(2))

	parent := f.built(t, hours(0))
	child := createTask(t, f.local, f.owner)
	require(t, f.local.AttachTask(f.owner, child.ID, parent.ID))
	f.publish(t, parent.ID, 8, hours(1))
	f.merge(t, parent.ID, 8, hours(2), hours(2))

	got := f.query(t, fixtureTime, hours(24))
	assertInterval(t, got.ReadyToPROpen, interval(0, 0))
	assertInterval(t, got.PROpenToMerged.IntervalMetrics, interval(0, 0))
	assertEqual(t, got.PROpenToMerged.ProviderMergeTime, uint64(0))
}

func TestThroughputLegacyHistoryStaysUnknown(t *testing.T) {
	f := newThroughputFixture(t)
	// A receipt without a recorded time, merged later.
	merged := f.built(t, hours(0))
	f.publish(t, merged.ID, 1, time.Time{})
	f.merge(t, merged.ID, 1, time.Time{}, hours(3))
	// An untimed receipt that has not merged has no end to anchor it.
	f.publish(t, f.built(t, hours(0)).ID, 2, time.Time{})
	// Unknown workflow: a task with no audited history at all.
	f.publish(t, taskID(900), 3, hours(2))
	// A workflow gap removes the Build start, as for Build cycle.
	gapped := f.built(t, hours(0))
	require(t, commitTracking(f.db, nil, nil, AuditEvent{Kind: "workflow.qa_started", ProjectID: f.owner, TaskID: gapped.ID,
		At: hours(1), Phase: PhaseQA, Status: StatusRunning, PreviousPhase: PhaseShaping, PreviousStatus: StatusQueued}))
	f.publish(t, gapped.ID, 4, hours(2))

	got := f.query(t, fixtureTime, hours(24))
	assertInterval(t, got.ReadyToPROpen, interval(0, 3))
	assertInterval(t, got.PROpenToMerged.IntervalMetrics, interval(0, 1))
	assertEqual(t, got.PROpenToMerged.ObservedMergeTime, uint64(1))
}

func TestThroughputWindowIsAnchoredAtEachEnd(t *testing.T) {
	f := newThroughputFixture(t)
	edge := f.built(t, hours(0))
	f.publish(t, edge.ID, 1, hours(2))
	f.merge(t, edge.ID, 1, hours(10), hours(10))
	after := f.built(t, hours(0))
	f.publish(t, after.ID, 2, hours(10))

	// The window includes its start and excludes its end.
	start := f.query(t, hours(2), hours(10))
	assertInterval(t, start.ReadyToPROpen, interval(1, 0, 7200, 7200, 7200, 7200, 7200))
	assertInterval(t, start.PROpenToMerged.IntervalMetrics, interval(0, 0))
	// The merge is counted at its own end, not at its opening.
	end := f.query(t, hours(10), hours(11))
	assertInterval(t, end.ReadyToPROpen, interval(1, 0, 36000, 36000, 36000, 36000, 36000))
	assertInterval(t, end.PROpenToMerged.IntervalMetrics, interval(1, 0, 28800, 28800, 28800, 28800, 28800))
	before := f.query(t, hours(1), hours(2))
	assertInterval(t, before.ReadyToPROpen, interval(0, 0))
}

func TestThroughputNearestRankPercentiles(t *testing.T) {
	var one intervalSamples
	one.record(fixtureTime, fixtureTime.Add(52*time.Minute))
	assertInterval(t, one.metrics(), interval(1, 0, 3120, 3120, 3120, 3120, 3120))

	var two intervalSamples
	two.record(fixtureTime, fixtureTime.Add(time.Hour))
	two.record(fixtureTime, fixtureTime.Add(3*time.Hour))
	assertInterval(t, two.metrics(), interval(2, 0, 7200, 10800, 10800, 10800, 10800))

	var hundred intervalSamples
	for i := 100; i >= 1; i-- {
		hundred.record(fixtureTime, fixtureTime.Add(time.Duration(i)*time.Minute))
	}
	hundred.record(time.Time{}, fixtureTime)
	hundred.record(fixtureTime, fixtureTime.Add(-time.Second))
	assertInterval(t, hundred.metrics(), interval(100, 2, 50.5*60, 75*60, 90*60, 95*60, 99*60))

	var none intervalSamples
	none.record(fixtureTime, time.Time{})
	assertInterval(t, none.metrics(), interval(0, 1))
}

func TestThroughputDurationFormat(t *testing.T) {
	for _, c := range []struct {
		seconds *float64
		want    string
	}{
		{nil, "—"},
		{seconds(0)[0], "0s"},
		{seconds(59.9)[0], "59s"},
		{seconds(60)[0], "1m"},
		{seconds(52*60 + 59)[0], "52m"},
		{seconds(3600)[0], "1h00m"},
		{seconds(6720)[0], "1h52m"},
		{seconds(51000)[0], "14h10m"},
		{seconds(86400 + 2*3600 + 59*60)[0], "1d02h"},
		{seconds(12*86400 + 23*3600)[0], "12d23h"},
	} {
		assertEqual(t, FormatThroughputDuration(c.seconds), c.want)
	}
}

func TestThroughputHumanReportAndDailyReportOmission(t *testing.T) {
	f := newThroughputFixture(t)
	task := f.built(t, hours(0))
	f.publish(t, task.ID, 1, hours(1))
	f.merge(t, task.ID, 1, time.Time{}, hours(2).Add(52*time.Minute))
	f.now = hours(30)
	report, err := f.local.QueryMetrics(t.Context(), MetricsQuery{ProjectID: f.owner, From: fixtureTime, To: hours(24)})
	require(t, err)
	text := FormatMetrics(report)
	for _, want := range []string{
		"Throughput, implementation tasks by interval end (not applicable to aggregate parents or external PR reviews):\n",
		"  Ready to build → PR open: n 1 (0 unknown). avg 1h00m, p75 1h00m, p90 1h00m, p95 1h00m, p99 1h00m.\n",
		"  PR open → merged: n 1 (0 unknown). avg 1h52m, p75 1h52m, p90 1h52m, p95 1h52m, p99 1h52m.\n",
		"    Merge time: 0 from GitHub merged_at, 1 first observed by Shipit.\n",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("human report lacks %q:\n%s", want, text)
		}
	}
	empty := FormatMetrics(MetricsReport{CaughtUp: true, MetricsValues: &MetricsValues{Throughput: &ThroughputReport{}}})
	if !strings.Contains(empty, "Ready to build → PR open: n 0 (0 unknown). avg —, p75 —, p90 —, p95 —, p99 —.") {
		t.Fatalf("empty interval printed figures:\n%s", empty)
	}

	// Daily reports keep their figures and never carry the intervals.
	f.now = hours(48)
	daily, err := f.local.QueryDailyReport(t.Context(), DailyReportQuery{ProjectID: f.owner, Date: "2026-01-02", Timezone: "UTC"})
	require(t, err)
	if !daily.Metrics.CaughtUp || daily.Metrics.Throughput != nil || strings.Contains(FormatDailyReport(daily), "Throughput") {
		t.Fatalf("daily report changed: %+v", daily.Metrics)
	}
	raw, err := json.Marshal(daily)
	require(t, err)
	if strings.Contains(string(raw), "throughput") {
		t.Fatalf("daily JSON gained throughput: %s", raw)
	}
}

func TestThroughputJSONSchema(t *testing.T) {
	avg := 90.0
	raw, err := json.Marshal(MetricsValues{Throughput: &ThroughputReport{From: fixtureTime, To: hours(1),
		Implementation: ThroughputMetrics{ReadyToPROpen: IntervalMetrics{Samples: 1, AvgSeconds: &avg, P75Seconds: &avg,
			P90Seconds: &avg, P95Seconds: &avg, P99Seconds: &avg},
			PROpenToMerged: MergedIntervalMetrics{IntervalMetrics: IntervalMetrics{Unknown: 2}, ProviderMergeTime: 1, ObservedMergeTime: 1}}}})
	require(t, err)
	var decoded struct {
		Throughput map[string]any `json:"throughput"`
	}
	require(t, json.Unmarshal(raw, &decoded))
	implementation := decoded.Throughput["implementation"].(map[string]any)
	assertEqual(t, fmt.Sprint(implementation["ready_to_pr_open"]),
		"map[avg_seconds:90 p75_seconds:90 p90_seconds:90 p95_seconds:90 p99_seconds:90 samples:1 unknown:0]")
	assertEqual(t, fmt.Sprint(implementation["pr_open_to_merged"]),
		"map[avg_seconds:<nil> observed_merge_time:1 p75_seconds:<nil> p90_seconds:<nil> p95_seconds:<nil> p99_seconds:<nil> provider_merge_time:1 samples:0 unknown:2]")
	for _, key := range []string{"from", "to", "implementation"} {
		if _, ok := decoded.Throughput[key]; !ok {
			t.Fatalf("throughput lacks %q: %s", key, raw)
		}
	}
	assertEqual(t, len(decoded.Throughput), 3)
}

func TestThroughputBuildRejectsMisplacedRecordedTime(t *testing.T) {
	f := newThroughputFixture(t)
	repair := f.buildRow(taskID(1), 1, hours(1), true)
	assertEqual(t, repair.valid(), false)
	unpublished := f.buildRow(taskID(1), 1, hours(1), false)
	unpublished.Publication = publication.Result{}
	assertEqual(t, unpublished.valid(), false)
	assertEqual(t, f.buildRow(taskID(1), 1, hours(1), false).valid(), true)
}

func metricFactRows(t *testing.T, db *store.Store, owner project.ID) []store.Record {
	t.Helper()
	var rows []store.Record
	require(t, db.ReadRecords(func(view store.RecordView) error {
		for after := ""; ; {
			page, err := view.Scan(metricNamespace(owner), after, metricBatchSize)
			require(t, err)
			rows = append(rows, page...)
			if len(page) < metricBatchSize {
				return nil
			}
			after = page[len(page)-1].Key
		}
	}))
	return rows
}

// An upgraded database already classified its history without throughput
// facts. It classifies that history again for those facts alone, reporting
// lag meanwhile, and reaches the same facts as a new database.
func TestThroughputClassifiesHistoryAfterUpgrade(t *testing.T) {
	f := newThroughputFixture(t)
	task := f.built(t, hours(0))
	filler := make([]store.NewEvent, metricBatchSize*metricPasses)
	for i := range filler {
		filler[i] = store.NewEvent{Namespace: "unrelated", Data: []byte("not a metric")}
	}
	require(t, f.db.WriteIf(nil, nil, filler))
	f.publish(t, task.ID, 1, hours(1))
	f.merge(t, task.ID, 1, hours(3), hours(3))
	window := MetricsQuery{ProjectID: f.owner, From: fixtureTime, To: hours(24)}
	f.now = hours(30)
	var fresh MetricsReport
	for range 3 {
		var err error
		fresh, err = f.local.QueryMetrics(t.Context(), window)
		require(t, err)
	}
	if !fresh.CaughtUp {
		t.Fatalf("new database did not catch up: %+v", fresh)
	}
	assertInterval(t, fresh.Throughput.Implementation.ReadyToPROpen, interval(1, 0, 3600, 3600, 3600, 3600, 3600))
	facts := metricFactRows(t, f.db, f.owner)

	// Remove what only this version classifies, as an older binary left it.
	var downgrade []store.Change
	for _, row := range facts {
		if strings.Contains(string(row.Value), `"publication"`) || strings.Contains(string(row.Value), `"merge"`) {
			downgrade = append(downgrade, store.Change{Namespace: metricNamespace(f.owner), Key: row.Key, Delete: true})
		}
	}
	assertEqual(t, len(downgrade), 2)
	downgrade = append(downgrade, store.Change{Namespace: metricCheckpoint, Key: "throughput", Delete: true})
	require(t, f.db.WriteIf(nil, downgrade, []store.NewEvent{{Namespace: metricCheckpoint}}))

	lag, err := f.local.QueryMetrics(t.Context(), window)
	require(t, err)
	if lag.CaughtUp || lag.MetricsValues != nil || lag.EvidenceWatermark != metricBatchSize*metricPasses ||
		lag.SourceWatermark != fresh.SourceWatermark {
		t.Fatalf("history classification did not report lag: %+v", lag)
	}
	upgraded, err := f.local.QueryMetrics(t.Context(), window)
	require(t, err)
	if !upgraded.CaughtUp || upgraded.EvidenceWatermark != fresh.EvidenceWatermark {
		t.Fatalf("upgraded database did not catch up: %+v", upgraded)
	}
	upgraded.AsOf = fresh.AsOf
	freshJSON, err := json.Marshal(fresh)
	require(t, err)
	upgradedJSON, err := json.Marshal(upgraded)
	require(t, err)
	assertEqual(t, string(upgradedJSON), string(freshJSON))
	again := metricFactRows(t, f.db, f.owner)
	assertEqual(t, len(again), len(facts))
	for i := range facts {
		assertEqual(t, again[i].Key, facts[i].Key)
		assertEqual(t, string(again[i].Value), string(facts[i].Value))
	}
}

func TestThroughputRejectsDamagedCursorAndEvidence(t *testing.T) {
	for _, fault := range []string{"malformed cursor", "cursor after checkpoint", "build", "observation"} {
		t.Run(fault, func(t *testing.T) {
			f := newThroughputFixture(t)
			createTask(t, f.local, f.owner)
			window := MetricsQuery{ProjectID: f.owner, From: fixtureTime.Add(-time.Hour), To: fixtureTime}
			_, err := f.local.QueryMetrics(t.Context(), window)
			require(t, err)
			switch fault {
			case "malformed cursor":
				damageDeliveryFixture(t, f.db, metricCheckpoint, "throughput", []byte("invalid"))
			case "cursor after checkpoint":
				damageDeliveryFixture(t, f.db, metricCheckpoint, "throughput", []byte("999"))
			case "build":
				// Damaged history also fails classification after an upgrade.
				require(t, f.db.WriteIf(nil, nil, []store.NewEvent{{Namespace: buildNamespace, Data: []byte(`{}`)}}))
				_, err = f.local.QueryMetrics(t.Context(), window)
				assertError(t, err, store.ErrCorrupt)
				var head uint64
				require(t, f.db.ReadRecords(func(view store.RecordView) error {
					head = view.EventHead(metricCheckpoint)
					return nil
				}))
				change, event := deliveryWrite(metricCheckpoint, "source", head)
				require(t, f.db.WriteIf(nil, []store.Change{change, {Namespace: metricCheckpoint, Key: "throughput", Delete: true}},
					[]store.NewEvent{event}))
			case "observation":
				f.write(t, prObservationNamespace, PRObservation{ProjectID: f.owner})
			}
			_, err = f.local.QueryMetrics(t.Context(), window)
			assertError(t, err, store.ErrCorrupt)
		})
	}
}

func TestThroughputOverviewUsesThirtyDays(t *testing.T) {
	f := newThroughputFixture(t)
	task := f.built(t, hours(0))
	f.publish(t, task.ID, 1, hours(1))
	f.now = hours(20 * 24)
	request := OverviewRequest{ProjectID: f.owner, Phase: PhaseBuild}
	snapshot, err := f.local.Overview(t.Context(), request)
	require(t, err)
	r := snapshot.Metrics
	end := snapshot.At.Truncate(time.Minute)
	if r == nil || !r.CaughtUp || !r.From.Equal(end.Add(-7*24*time.Hour)) || r.Throughput == nil ||
		!r.Throughput.From.Equal(end.Add(-30*24*time.Hour)) || !r.Throughput.To.Equal(end) {
		t.Fatalf("overview metrics windows = %+v", r)
	}
	assertInterval(t, r.Throughput.Implementation.ReadyToPROpen, interval(1, 0, 3600, 3600, 3600, 3600, 3600))
	assertEqual(t, snapshot.Matches(request), true)
	r.Throughput.From = r.From
	assertEqual(t, snapshot.Matches(request), false)
	r.Throughput.From, r.Throughput.To = end.Add(-30*24*time.Hour), end.Add(-time.Minute)
	assertEqual(t, snapshot.Matches(request), false)
	// An older daemon supplies no throughput; the flow figures still match.
	r.Throughput = nil
	assertEqual(t, snapshot.Matches(request), true)
}

// An open PR observation is not a merge, and cancellation at any point of
// the replay, throughput included, returns no values.
func TestThroughputPendingObservationAndCancellation(t *testing.T) {
	f := newThroughputFixture(t)
	task := f.built(t, hours(0))
	f.publish(t, task.ID, 1, hours(1))
	head := strings.Repeat("d", 40)
	f.write(t, prObservationNamespace, PRObservation{ProjectID: f.owner, TaskID: task.ID,
		Pull: scm.PullRequest{Repository: throughputRepo, Number: 1}, PullID: 1001, State: PRPending,
		Head: head, Base: strings.Repeat("a", 40), ObservedAt: hours(2)})
	got := f.query(t, fixtureTime, hours(24))
	assertInterval(t, got.ReadyToPROpen, interval(1, 0, 3600, 3600, 3600, 3600, 3600))
	assertInterval(t, got.PROpenToMerged.IntervalMetrics, interval(0, 0))

	query := MetricsQuery{ProjectID: f.owner, From: fixtureTime, To: hours(24)}
	require(t, f.db.ReadRecords(func(view store.RecordView) error {
		for checks := 1; ; checks++ {
			values, err := projectMetricValues(&metricsCancelAfter{Context: t.Context(), checks: checks}, view, query, &query, hours(30))
			if err == nil {
				assertEqual(t, values.Throughput.Implementation.ReadyToPROpen.Samples, uint64(1))
				return nil
			}
			assertError(t, err, context.Canceled)
			assertEqual(t, values, (*MetricsValues)(nil))
		}
	}))
}
