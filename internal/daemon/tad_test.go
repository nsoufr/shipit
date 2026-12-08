package daemon

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/store"
	"github.com/contribyard/shipit/internal/tracking"
)

func TestTADWireRejectsMalformedRequests(t *testing.T) {
	cfg := layout(t)
	cancel, done := start(t, cfg)
	defer func() { cancel(); stopped(t, done) }()
	client := Client{RuntimeDir: cfg.RuntimeDir}
	_, err := client.CreateProject(t.Context(), projectOne, tracking.ProjectDraft{Name: "Monitoring"})
	check(t, err)
	task, err := client.CreateTask(t.Context(), projectOne, tracking.NewTask{Title: "Pending delivery"})
	check(t, err)
	scope := fmt.Sprintf(`"project_id":%q,"task_id":%q`, projectOne, task.ID)
	for _, tc := range []struct{ name, method, params, code string }{
		{"null optional ID", tadInspect, scope + `,"schedule_id":null`, "invalid_request"},
		{"unknown action member", tadInspect, scope + `,"run":true`, "invalid_request"},
		{"duplicate task", tadInspect, scope + fmt.Sprintf(`,"task_id":%q`, task.ID), "invalid_request"},
		{"required expected version", tadPublish, scope + `,"task_revision":1,"actor":"fixture"`, "invalid_input"},
		{"lossy timestamp", tadDecide, scope + fmt.Sprintf(`,"schedule_id":%q,"window":1,"revision":2,"action":"reschedule","actor":"Fixture","at":"2026-02-03T00:00:00.1234567891Z"`, strings.Repeat("a", 32)), "invalid_request"},
		{"oversized signed fields", tadPublish, scope + `,"instructions":"` + strings.Repeat("a", maxFrame*2) + `","task_revision":1,"plan_version":0,"actor":"fixture"`, "invalid_input"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := fmt.Sprintf("{\"version\":1,\"method\":%q,\"params\":{%s}}\n", tc.method, tc.params)
			want := fmt.Sprintf("{\"version\":1,\"error\":%q}\n", tc.code)
			if got := rawTracking(t, cfg, req); string(got) != want {
				t.Fatalf("response %.256s, want %s", got, want)
			}
		})
	}
	view, err := client.InspectTAD(t.Context(), projectOne, task.ID, "")
	check(t, err)
	if view.Plan != nil || view.Schedule != nil || !strings.Contains(view.BlockedReason, "paused") {
		t.Fatalf("malformed requests mutated monitoring: %+v", view)
	}
}

func TestTADClientVerifiesDecisionScopeAndHistory(t *testing.T) {
	task := tracking.TaskID(strings.Repeat("3", 32))
	schedule := strings.Repeat("4", 32)
	at := time.Date(2026, 2, 3, 0, 0, 0, 123, time.UTC)
	input := tracking.TADDecisionInput{Action: tracking.TADRun, Actor: "Fixture", Revision: 2}
	decision := tracking.TADDecision{TADDecisionInput: input, ProjectID: projectOne, TaskID: task, ScheduleID: schedule, Window: 1,
		Version: 1, DecidedAt: at, IntentAt: at, DueAt: at.Add(-time.Hour), InboxID: tracking.InboxID(strings.Repeat("5", 32))}
	other := decision
	other.TaskID = tracking.TaskID(strings.Repeat("6", 32))
	foreign, closePeer := evidenceResultPeer(t, tadDecide, other)
	_, err := foreign.DecideTAD(t.Context(), projectOne, task, schedule, 1, input)
	closePeer()
	if !errors.Is(err, ErrProtocol) || !errors.Is(err, ErrUncertainWrite) {
		t.Fatalf("foreign decision returned %v", err)
	}
	scope := "tracking.tad_decisions." + string(projectOne) + "." + string(task) + "." + schedule + ".1"
	cursor := scope + ":0000000000000001"
	for _, tc := range []struct {
		name   string
		page   tracking.PageRequest
		result tracking.Page[tracking.TADDecision]
		valid  bool
	}{
		{"continuous page", tracking.PageRequest{Limit: 1}, tracking.Page[tracking.TADDecision]{Items: []tracking.TADDecision{decision}, NextCursor: cursor}, true},
		{"foreign version", tracking.PageRequest{}, tracking.Page[tracking.TADDecision]{Items: []tracking.TADDecision{other}}, false},
		{"over limit", tracking.PageRequest{Limit: 1}, tracking.Page[tracking.TADDecision]{Items: []tracking.TADDecision{decision, decision}}, false},
		{"malformed page request cursor", tracking.PageRequest{Cursor: "bogus"}, tracking.Page[tracking.TADDecision]{Items: []tracking.TADDecision{}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			peer, closePeer := evidenceResultPeer(t, tadHistory, tc.result)
			_, err := peer.ListTADDecisions(t.Context(), projectOne, task, schedule, 1, tc.page)
			closePeer()
			if (err == nil) != tc.valid {
				t.Fatalf("history validity %v, want %v", err, tc.valid)
			}
		})
	}
	peer, closePeer := trackingReplyPeer(t, tadInspect, []byte(fmt.Sprintf(`{"version":1,"result":{"project_id":%q,"task_id":%q,"task_revision":1,"plan_version":0,"available_source":{},"plan":null}}`+"\n", projectOne, task)))
	_, err = peer.InspectTAD(t.Context(), projectOne, task, "")
	closePeer()
	if !errors.Is(err, ErrProtocol) {
		t.Fatalf("null plan was accepted: %v", err)
	}
}

func TestTADStartupRetriesInvalidConfiguration(t *testing.T) {
	cfg := layout(t)
	cfg.ConfigFile = filepath.Join(t.TempDir(), "config.json")
	check(t, os.WriteFile(cfg.ConfigFile, []byte("{"), 0600))
	cancel, done := start(t, cfg)
	defer func() { cancel(); stopped(t, done) }()
	client := Client{RuntimeDir: cfg.RuntimeDir}
	_, err := client.CreateProject(t.Context(), projectOne, tracking.ProjectDraft{Name: "Pending configuration"})
	check(t, err)
	task, err := client.CreateTask(t.Context(), projectOne, tracking.NewTask{Title: "Blocked"})
	check(t, err)
	_, err = client.PublishTADPlan(t.Context(), projectOne, task.ID, task.Revision, 0, tracking.TADPlanInput{Actor: "Fixture"})
	if !errors.Is(err, ErrServer) {
		t.Fatalf("invalid settings returned %v", err)
	}
	// Allow the isolated daemon to encounter invalid settings on a regular tick,
	// then fix only the test configuration.
	select {
	case <-time.After(1100 * time.Millisecond):
	case <-t.Context().Done():
		t.Fatal("fixture canceled before scheduling tick")
	}
	check(t, os.WriteFile(cfg.ConfigFile, []byte(`{"version":1}`), 0600))
}

func TestTADWorkerKeepsRecoveryCutoffOnFailedSweep(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "fixture.db"))
	check(t, err)
	defer func() { check(t, db.Close()) }()
	cutoff := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	worker := tadWorker{local: tracking.NewLocal(db, func() time.Time { return cutoff }), startup: cutoff}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := worker.sweep(ctx); !errors.Is(err, context.Canceled) || worker.startup != cutoff {
		t.Fatalf("failed startup changed recovery cutoff: %v %v", worker.startup, err)
	}
	check(t, worker.sweep(t.Context()))
	if !worker.startup.IsZero() {
		t.Fatal("successful startup left the downtime cutoff active")
	}
	if isTADMethod("unrelated") {
		t.Fatal("unrelated requests entered the TAD protocol")
	}
}
