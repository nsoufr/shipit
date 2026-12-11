package main

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/project"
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
		Phases            []struct {
			Phase         tracking.Phase              `json:"phase"`
			StatusSeconds map[tracking.Status]float64 `json:"status_seconds"`
			QueuedAtEnd   uint64                      `json:"queued_at_end"`
		} `json:"phases"`
	}
	read := func() report {
		stop := f.startDaemon(t, "daemon")
		defer stop(syscall.SIGTERM)
		value := successJSON[report](t, f, query...)
		human := f.call(t, query...)
		if human.code != 0 || !strings.Contains(human.out, "queued 3600.000s") || !strings.Contains(human.out, "Evidence watermark") {
			t.Fatalf("human metrics lost the queue or snapshot: %+v", human)
		}
		if value.ProjectID != owner.ID || value.EvidenceWatermark == 0 || len(value.Phases) != 6 || value.Phases[0].Phase != tracking.PhaseBacklog ||
			value.Phases[0].StatusSeconds[tracking.StatusQueued] != 3600 || value.Phases[0].QueuedAtEnd != 1 {
			t.Fatalf("metrics lost persisted queue time: %+v", value)
		}
		return value
	}
	before, after := read(), read()
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("restart changed evidence-only report: before=%+v after=%+v", before, after)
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
		DonePhase: tracking.PhaseShip, LeadTime: tracking.DurationMetrics{Samples: 2, TotalSeconds: 9, Unknown: 1}}})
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
