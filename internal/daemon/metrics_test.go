package daemon

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/tracking"
)

func TestMetricsClientRejectsImproperReports(t *testing.T) {
	day := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	query := tracking.MetricsQuery{ProjectID: projectOne, From: day, To: day.Add(time.Hour)}
	base := tracking.MetricsReport{MetricsQuery: query, AsOf: query.To, EvidenceWatermark: 5, SourceWatermark: 5,
		CaughtUp: true, MetricsValues: &tracking.MetricsValues{DonePhase: tracking.PhaseShip}}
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
