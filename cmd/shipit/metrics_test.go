package main

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/scm"
	"github.com/contribyard/shipit/internal/scm/publication"
	"github.com/contribyard/shipit/internal/store"
	"github.com/contribyard/shipit/internal/tracking"
)

func TestMetricsCLISmoke(t *testing.T) {
	f := newCLIFixture(t)
	repo, _ := prepareOnboardingRepo(t, f)
	owner, err := project.Discover(t.Context(), repo)
	sessionOK(t, err)
	sessionOK(t, os.MkdirAll(f.data, 0700))
	path := filepath.Join(f.data, "shipit.db")
	db, err := store.Open(path)
	sessionOK(t, err)
	clock := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	local := tracking.NewLocal(db, func() time.Time { return clock })
	_, err = local.CreateProject(owner.ID, tracking.ProjectDraft{Name: "Metrics"})
	sessionOK(t, err)
	_, err = local.CreateTask(owner.ID, tracking.NewTask{Title: "Queued fixture"})
	sessionOK(t, err)
	sessionOK(t, db.Close())

	query := []string{"metrics", "--repo", repo, "--from", "2026-01-01T00:00:00Z", "--to", "2026-01-01T01:00:00Z"}
	type report struct {
		ProjectID         project.ID `json:"project_id"`
		EvidenceWatermark uint64     `json:"evidence_watermark"`
		Implementation    struct {
			QueueSeconds float64 `json:"queue_seconds"`
		} `json:"implementation"`
	}
	read := func() report {
		stop := f.startDaemon(t, "daemon")
		defer stop(syscall.SIGTERM)
		value := successJSON[report](t, f, query...)
		human := f.call(t, query...)
		if human.code != 0 || !strings.Contains(human.out, "Queue 3600.000s") || !strings.Contains(human.out, "Evidence watermark") {
			t.Fatalf("human metrics lost the queue or snapshot: %+v", human)
		}
		if value.ProjectID != owner.ID || value.EvidenceWatermark == 0 || value.Implementation.QueueSeconds != 3600 {
			t.Fatalf("metrics lost persisted queue time: %+v", value)
		}
		return value
	}
	before, after := read(), read()
	if before != after {
		t.Fatalf("restart changed evidence-only report: before=%+v after=%+v", before, after)
	}
}

// The throughput intervals reach both outputs from real bbolt evidence: a
// release into Build, a ready Build's draft receipt and a merge observation
// without GitHub merged_at.
func TestMetricsCLIThroughput(t *testing.T) {
	f := newCLIFixture(t)
	repo, _ := prepareOnboardingRepo(t, f)
	owner, err := project.Discover(t.Context(), repo)
	sessionOK(t, err)
	sessionOK(t, os.MkdirAll(f.data, 0700))
	db, err := store.Open(filepath.Join(f.data, "shipit.db"))
	sessionOK(t, err)
	clock := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	local := tracking.NewLocal(db, func() time.Time { return clock })
	_, err = local.CreateProject(owner.ID, tracking.ProjectDraft{Name: "Metrics"})
	sessionOK(t, err)
	task, err := local.CreateTask(owner.ID, tracking.NewTask{Title: "Throughput fixture"})
	sessionOK(t, err)
	for _, step := range []tracking.WorkflowStep{tracking.QueueShaping, tracking.StartShaping, tracking.AwaitShapingDecision} {
		task, err = local.TransitionTask(owner.ID, task.ID, task.Revision, step, task.PR)
		sessionOK(t, err)
	}
	artifacts, err := tracking.OpenArtifacts(local, t.TempDir())
	sessionOK(t, err)
	plan, err := artifacts.CreateArtifact(owner.ID, task.ID, tracking.ArtifactDraft{Title: "Plan"}, strings.NewReader("Plan v1"))
	sessionOK(t, err)
	_, _, err = local.RecordHumanDecision(owner.ID, task.ID, task.Revision, tracking.DecisionInput{Action: tracking.Release,
		Actor: "reviewer", Plan: tracking.PlanVersion{ArtifactID: plan.ID, Version: plan.Version}})
	sessionOK(t, err)

	run := tracking.RunID("run_" + strings.Repeat("1", 32))
	head, base := strings.Repeat("d", 40), strings.Repeat("a", 40)
	repository := scm.Repository{Owner: "example", Name: "project", ID: 22}
	build := tracking.Build{BuildSpec: tracking.BuildSpec{Route: config.Route{Harness: config.Codex, Model: "exact"},
		Repository: tracking.ProjectRepository{ProjectID: owner.ID, CommonDir: owner.CommonDir}, Source: base,
		GraphRevision: string(owner.ID), BaseSHA: base, SCM: config.BuildSCM{Repository: repository, BaseBranch: "main",
			AuthorID: 31, TokenEnv: "SHIPIT_BUILD_TOKEN_FIXTURE"}},
		ProjectID: owner.ID, RunID: run, TaskID: task.ID, Branch: "shipit/" + string(run),
		Candidate: tracking.BuildCandidate{Head: head, Tree: strings.Repeat("b", 40),
			Report: tracking.InboxArtifactRef{ID: plan.ID, Version: 1}},
		DraftFenced: true, BranchObserved: true, BranchHead: head, Outcome: tracking.BuildReady,
		Publication:           publication.Result{ID: string(run), Status: publication.Confirmed},
		CurrentPull:           tracking.BuildPull{Number: 5, ID: 500, Branch: "shipit/" + string(run), Head: head},
		PublicationRecordedAt: clock.Add(52 * time.Minute)}
	merged := clock.Add(52*time.Minute + 26*time.Hour + 30*time.Minute)
	observation := tracking.PRObservation{ProjectID: owner.ID, TaskID: task.ID, Pull: scm.PullRequest{Repository: repository, Number: 5},
		PullID: 500, State: tracking.PRMerged, MergedHead: head, Head: head, Base: base, ObservedAt: merged,
		Merge: tracking.PRMergeReceipt{Revision: strings.Repeat("e", 40), ObservedAt: merged}}
	rawBuild, err := json.Marshal(build)
	sessionOK(t, err)
	rawObservation, err := json.Marshal(observation)
	sessionOK(t, err)
	sessionOK(t, db.WriteIf(nil, nil, []store.NewEvent{{Namespace: "execution.builds", Data: rawBuild},
		{Namespace: "pr.github_observation", Data: rawObservation}}))
	sessionOK(t, db.Close())

	stop := f.startDaemon(t, "daemon")
	defer stop(syscall.SIGTERM)
	query := []string{"metrics", "--repo", repo, "--from", "2026-01-01T00:00:00Z", "--to", "2026-01-03T00:00:00Z"}
	value := successJSON[struct {
		Throughput struct {
			From           time.Time                  `json:"from"`
			To             time.Time                  `json:"to"`
			Implementation tracking.ThroughputMetrics `json:"implementation"`
		} `json:"throughput"`
	}](t, f, query...).Throughput
	open, closed := value.Implementation.ReadyToPROpen, value.Implementation.PROpenToMerged
	if !value.From.Equal(clock) || !value.To.Equal(clock.Add(48*time.Hour)) || open.Samples != 1 || open.Unknown != 0 ||
		*open.AvgSeconds != 3120 || *open.P99Seconds != 3120 || closed.Samples != 1 || *closed.P75Seconds != 95400 ||
		closed.ObservedMergeTime != 1 || closed.ProviderMergeTime != 0 {
		t.Fatalf("throughput JSON = %+v", value)
	}
	human := f.call(t, query...)
	for _, want := range []string{
		"  Ready to build → PR open: n 1 (0 unknown). avg 52m, p75 52m, p90 52m, p95 52m, p99 52m.\n",
		"  PR open → merged: n 1 (0 unknown). avg 1d02h, p75 1d02h, p90 1d02h, p95 1d02h, p99 1d02h.\n",
		"    Merge time: 0 from GitHub merged_at, 1 first observed by Shipit.\n",
	} {
		if human.code != 0 || !strings.Contains(human.out, want) {
			t.Fatalf("human metrics lack %q: %+v", want, human)
		}
	}
}

func TestMetricsCLIArguments(t *testing.T) {
	f := newCLIFixture(t)
	times := []string{"--from", "2026-01-01T00:00:00Z", "--to", "2026-01-02T00:00:00Z"}
	if help := f.call(t, "metrics", "--help"); help.code != 0 || !strings.Contains(help.out, "--from RFC3339 --to RFC3339") {
		t.Fatalf("metrics help did not show the window: %+v", help)
	}
	for _, args := range [][]string{
		{"--bogus"}, {"extra"}, {"--repo", "/tmp", "--project-id", "other"},
		{"--from", "bad", "--to", times[3]}, {"--from", times[1], "--to", "bad"},
	} {
		jsonError(t, f.call(t, append([]string{"--json", "metrics"}, args...)...), 2, "invalid_arguments")
	}
	notProject := append([]string{"--json", "metrics", "--project-id", "bad"}, times...)
	jsonError(t, f.call(t, notProject...), 4, "invalid_input")
	if broken := f.call(t, append([]string{"--runtime-dir", "relative", "metrics"}, times...)...); broken.code == 0 || broken.errOut == "" {
		t.Fatalf("relative daemon runtime directory was accepted: %+v", broken)
	}
}

func TestMetricsHumanDistinguishesLagAndKnownTiming(t *testing.T) {
	lag := tracking.FormatMetrics(tracking.MetricsReport{EvidenceWatermark: 5, SourceWatermark: 8})
	if !strings.Contains(lag, "5 of 8") || !strings.Contains(lag, "catching up") || strings.Contains(lag, "Implementation") {
		t.Fatalf("reported partial statistics: %q", lag)
	}
	report := tracking.FormatMetrics(tracking.MetricsReport{CaughtUp: true, MetricsValues: &tracking.MetricsValues{
		Implementation: tracking.FlowMetrics{LeadTime: tracking.DurationMetrics{Samples: 2, TotalSeconds: 9, Unknown: 1}}}})
	if !strings.Contains(report, "4.500s mean (2 measured, 1 unknown)") {
		t.Fatalf("human report hid denominator: %q", report)
	}
}

// A failed usage read fails the command rather than reporting metrics
// without their tokens and quota.
func TestMetricsCLIUsageFailure(t *testing.T) {
	f, listener := newCLIFixture(t).withPeer(t, "metrics-usage")
	owner := strings.Repeat("a", 64)
	done := servePeer(t, listener, func(conn *net.UnixConn, req requestFrame) error {
		if req.Method != "metrics.query" {
			return fmt.Errorf("unexpected method %q", req.Method)
		}
		return json.NewEncoder(conn).Encode(map[string]any{"version": 1, "result": map[string]any{
			"project_id": owner, "from": "2026-01-01T00:00:00Z", "to": "2026-01-02T00:00:00Z", "as_of": "2026-01-03T00:00:00Z",
			"evidence_watermark": 1, "source_watermark": 2, "caught_up": false}})
	}, func(conn *net.UnixConn, req requestFrame) error {
		if req.Method != "usage.runs" {
			return fmt.Errorf("unexpected method %q", req.Method)
		}
		return json.NewEncoder(conn).Encode(map[string]any{"version": 1, "error": "invalid_input"})
	})
	result := f.call(t, "--json", "metrics", "--project-id", owner, "--from", "2026-01-01T00:00:00Z", "--to", "2026-01-02T00:00:00Z")
	done()
	jsonError(t, result, 4, "invalid_input")
}

func TestMetricsCLIEvidenceLimit(t *testing.T) {
	f, listener := newCLIFixture(t).withPeer(t, "metrics-limit")
	done := servePeer(t, listener, func(conn *net.UnixConn, req requestFrame) error {
		if req.Method != "metrics.query" {
			return fmt.Errorf("unexpected method %q", req.Method)
		}
		return json.NewEncoder(conn).Encode(map[string]any{"version": 1, "error": "metrics_evidence_limit"})
	})
	result := f.call(t, "--json", "metrics", "--project-id", strings.Repeat("a", 64),
		"--from", "2026-01-01T00:00:00Z", "--to", "2026-01-02T00:00:00Z")
	done()
	jsonError(t, result, 1, "metrics_evidence_limit")
}
