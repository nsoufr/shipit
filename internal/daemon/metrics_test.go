package daemon

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/tracking"
)

func TestMetricsTADRecoveryNeedsCurrentScopedProof(t *testing.T) {
	f, task, deployed := setupTADDaemon(t, `{"harness":"codex","model":"fixture-tad-exact"}`)
	dir := t.TempDir()
	output, peer := filepath.Join(dir, "result"), filepath.Join(dir, "peer")
	checks := []tracking.TADCheck{
		{ID: "health", Service: "fixture", Command: "/bin/cat " + qaShellQuote(output), Expected: "healthy", Defect: "regressed"},
		{ID: "peer", Service: "fixture", Command: "/bin/cat " + qaShellQuote(peer), Expected: "healthy", Defect: "regressed"},
	}
	ok := tracking.TADReading{Deployment: "verified-fixture", Revision: deployed, Environment: "production", Service: "fixture", Value: "healthy"}
	bad := ok
	bad.Value = "regressed"
	f.cfg.nativeCodexPath = probeFixtureExecutable(t, tadFixtureNative(t, deployed, checks, ok, bad))
	cancel, done := start(t, f.cfg)
	defer func() {
		cancel()
		stopped(t, done)
	}()
	client := Client{RuntimeDir: f.cfg.RuntimeDir}
	initial := waitTADView(t, client, f, task.ID, func(view tracking.TADView) bool { return view.Schedule != nil })
	plan, err := client.PublishTADPlan(t.Context(), f.owner, task.ID, initial.TaskRevision, 0, tracking.TADPlanInput{
		Actor: "Reviewer", Source: initial.Source, Instructions: "Read the approved synthetic production check.",
		Environment: "production", Capability: tracking.TADShellCapability, Checks: checks, Offsets: []int64{0, 1, 2, 3, 4}})
	check(t, err)
	begin := initial.Schedule.Anchor.Add(-time.Minute)
	read := func() tracking.MetricsReport {
		t.Helper()
		report, err := client.QueryMetrics(t.Context(), tracking.MetricsQuery{ProjectID: f.owner, From: begin, To: time.Now().UTC()})
		check(t, err)
		if !report.CaughtUp {
			t.Fatalf("unexpected fixture lag: %+v", report)
		}
		return report
	}
	var firstDetection time.Time
	for i, outcome := range []tracking.TADOutcome{tracking.TADDefect, tracking.TADDefect, tracking.TADPartial, tracking.TADInconclusive, tracking.TADPassed} {
		reading := bad
		switch outcome {
		case tracking.TADInconclusive:
			reading.Value = "ambiguous"
		case tracking.TADPartial, tracking.TADPassed:
			reading = ok
		}
		check(t, os.WriteFile(output, []byte(qaJSON(t, reading)), 0600))
		if outcome == tracking.TADPartial || outcome == tracking.TADInconclusive {
			check(t, os.WriteFile(peer, []byte("unreviewed"), 0600))
		} else {
			check(t, os.WriteFile(peer, []byte(qaJSON(t, ok)), 0600))
		}
		view := waitTADView(t, client, f, task.ID, func(view tracking.TADView) bool { return view.Schedule.PlanVersion == plan.Version })
		_, err := client.DecideTAD(t.Context(), f.owner, task.ID, view.Schedule.ID, i+1,
			tracking.TADDecisionInput{Action: tracking.TADRun, Actor: "Operator", Revision: view.Schedule.Jobs[i].Revision})
		check(t, err)
		finished := waitTADView(t, client, f, task.ID, func(view tracking.TADView) bool {
			return len(view.Attempts) > i && view.Attempts[i].Outcome != ""
		}).Attempts[i]
		if finished.Outcome != outcome {
			t.Fatalf("attempt %d got %s, want %s", i+1, finished.Outcome, outcome)
		}
		if i == 0 {
			firstDetection = finished.ObservedAt
		}
		report := read()
		if report.Implementation.Delivered != 1 || report.Monitoring.ProductionDefects != 1 || report.Monitoring.Due != 5 ||
			report.Implementation.TAD.Due != 5 || report.ExternalPRReviews.TAD.Due != 0 || report.AggregateParents.TAD.Due != 0 {
			t.Fatalf("observation duplicated delivery or a linked incident: %+v", report.MetricsValues)
		}
		if outcome != tracking.TADPassed {
			if report.Monitoring.VerifiedRecovery != (tracking.DurationMetrics{Unknown: 1}) {
				t.Fatalf("missing proof established recovery: %+v", report.Monitoring)
			}
		} else if report.Monitoring.VerifiedRecovery != (tracking.DurationMetrics{Samples: 1, TotalSeconds: finished.ObservedAt.Sub(firstDetection).Seconds()}) ||
			report.Monitoring.Covered != 3 || report.Monitoring.Results[tracking.TADDefect] != 2 || report.Monitoring.Results[tracking.TADInconclusive] != 1 {
			t.Fatalf("verified result did not give exactly one measured recovery: %+v", report.Monitoring)
		}
	}
}

func TestMetricsClientRejectsImproperReports(t *testing.T) {
	day := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	query := tracking.MetricsQuery{ProjectID: projectOne, From: day, To: day.Add(time.Hour)}
	base := tracking.MetricsReport{MetricsQuery: query, AsOf: query.To, EvidenceWatermark: 5, SourceWatermark: 5,
		CaughtUp: true, MetricsValues: &tracking.MetricsValues{}}
	for name, edit := range map[string]func(*tracking.MetricsReport){
		"foreign project":    func(r *tracking.MetricsReport) { r.ProjectID = "foreign" },
		"different start":    func(r *tracking.MetricsReport) { r.From = day.Add(time.Second) },
		"different end":      func(r *tracking.MetricsReport) { r.To = day.Add(time.Second) },
		"future as-of":       func(r *tracking.MetricsReport) { r.AsOf = day },
		"watermark ahead":    func(r *tracking.MetricsReport) { r.EvidenceWatermark++ },
		"false completeness": func(r *tracking.MetricsReport) { r.SourceWatermark++ },
		"missing report":     func(r *tracking.MetricsReport) { r.MetricsValues = nil },
	} {
		t.Run(name, func(t *testing.T) {
			report := base
			edit(&report)
			wire, err := json.Marshal(map[string]any{"version": 1, "result": report})
			check(t, err)
			client, finish := trackingReplyPeer(t, metricsQueryMethod, append(wire, '\n'))
			_, err = client.QueryMetrics(t.Context(), query)
			finish()
			if !errors.Is(err, ErrProtocol) {
				t.Fatalf("accepted contradictory report: %v", err)
			}
		})
	}
}

func TestMetricsClientRejectsInvalidWindowBeforeDial(t *testing.T) {
	query := tracking.MetricsQuery{ProjectID: projectOne, From: time.Now().UTC()}
	_, err := (Client{}).QueryMetrics(t.Context(), query)
	if !errors.Is(err, tracking.ErrInvalid) {
		t.Fatalf("invalid window reached the socket: %v", err)
	}
}

func TestMetricsEvidenceLimitPropagatesOnWire(t *testing.T) {
	value, code := resultOrError(tracking.MetricsReport{}, tracking.ErrMetricsEvidenceLimit)
	if value != nil || code != "metrics_evidence_limit" {
		t.Fatalf("metrics limit returned %#v, %q", value, code)
	}
	day := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	query := tracking.MetricsQuery{ProjectID: projectOne, From: day, To: day.Add(time.Hour)}
	client, finish := trackingReplyPeer(t, metricsQueryMethod, []byte("{\"version\":1,\"error\":\"metrics_evidence_limit\"}\n"))
	report, err := client.QueryMetrics(t.Context(), query)
	finish()
	if !errors.Is(err, tracking.ErrMetricsEvidenceLimit) || report.MetricsValues != nil {
		t.Fatalf("client returned %#v, %v", report, err)
	}
}
