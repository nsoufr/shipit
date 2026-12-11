package main

import (
	"crypto/sha256"
	"encoding/hex"
	jsonv2 "encoding/json/v2"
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
	"github.com/contribyard/shipit/internal/tracking"
)

func TestTADCLI(t *testing.T) {
	f := newCLIFixture(t)
	got := f.call(t, "tad", "--help")
	if got.code != 0 || !strings.Contains(got.out, "<list|history>") {
		t.Fatalf("expected read-only monitoring commands: %+v", got)
	}
}

func TestTADCLIArgumentRejection(t *testing.T) {
	owner := strings.Repeat("1", 64)
	task := strings.Repeat("2", 32)
	schedule := strings.Repeat("3", 32)
	scope := []string{"--project-id", owner, "--task-id", task}
	window := append(append([]string{}, scope...), "--schedule-id", schedule, "--window", "1")
	fixture := newCLIFixture(t)
	for _, tc := range []struct {
		name  string
		flags []string
	}{
		{"unknown command", []string{"alien"}},
		{"invalid task", []string{"list", "--task-id", "bad"}},
		{"two scopes", append([]string{"list", "--repo", "."}, scope...)},
		{"unexpected positional", append(append([]string{"list"}, scope...), "positional")},
		{"bad schedule ID", append(append([]string{"list"}, scope...), "--schedule-id", "invalid")},
		{"invalid project", []string{"list", "--project-id", "bad", "--task-id", task}},
		{"missing history window", append(append([]string{"history"}, scope...), "--schedule-id", schedule)},
		{"invalid window number", append(append([]string{"history"}, scope...), "--schedule-id", schedule, "--window", "bad")},
		{"invalid history page", append(append([]string{"history"}, window...), "--limit", "101")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result := fixture.call(t, append([]string{"tad"}, tc.flags...)...)
			want := 2
			if tc.name == "invalid project" || tc.name == "invalid history page" {
				want = 4
			}
			if result.code != want || result.out != "" {
				t.Fatalf("invalid input reached the daemon: %+v", result)
			}
		})
	}
	for _, action := range []string{"list", "history"} {
		help := fixture.call(t, "tad", action, "--help")
		if help.code != 0 || !strings.Contains(help.out, "tad "+action) {
			t.Fatalf("help for %s = %+v", action, help)
		}
	}
	for _, action := range []string{"plan", "run", "skip", "reschedule"} {
		jsonError(t, fixture.call(t, "--json", "tad", action, "--help"), 2, "invalid_arguments")
	}
	sessionOK(t, os.Mkdir(fixture.config, 0700))
	sessionOK(t, os.WriteFile(filepath.Join(fixture.config, "config.json"), []byte("{"), 0600))
	result := fixture.call(t, append([]string{"tad", "list"}, scope...)...)
	if result.code == 0 || result.out != "" || !strings.Contains(strings.ToLower(result.errOut), "configuration") {
		t.Fatalf("invalid settings produced a successful view: %+v", result)
	}
}

func TestTADHumanShowsObservedScopeNativeEvidenceAndDefect(t *testing.T) {
	now := time.Date(2026, 1, 20, 15, 0, 0, 0, time.UTC)
	reading := &tracking.TADReading{Deployment: "rollout", Revision: strings.Repeat("f", 40), Environment: "production", Service: "api", Value: "regressed"}
	attempt := tracking.TADAttempt{Window: 2, RunID: "run_fixture", Route: config.Route{Harness: config.ClaudeCode, Model: "selected"},
		ReservedAt: now, LaunchAt: now, ObservedAt: now, Outcome: tracking.TADDefect,
		Evidence: &tracking.InboxArtifactRef{ID: "native-fixture", Version: 1}, Readings: []tracking.TADObservation{
			{Check: "health", ToolID: "toolu_check", Outcome: tracking.TADDefect, Reading: reading, DefectTask: "defect-fixture"},
		}}
	view := tracking.TADView{Schedule: &tracking.TADSchedule{Jobs: []tracking.TADJob{{State: tracking.TADScheduled}, {State: tracking.TADAttempted}}}, Attempts: []tracking.TADAttempt{attempt}}
	text := humanResult(view)
	for _, want := range []string{"Window 2 run run_fixture", "claude-code", "Launch intent", "Observed at", "Native evidence native-fixture version 1",
		"toolu_check", `Observed "regressed" for service "api" in "production", deployment "rollout"`, "Linked Backlog task defect-fixture"} {
		if !strings.Contains(text, want) {
			t.Fatalf("missing %q in %s", want, text)
		}
	}
	gapView := tracking.TADView{Schedule: &tracking.TADSchedule{Gaps: []string{"Stored setup evidence was incomplete"},
		Jobs: []tracking.TADJob{{State: tracking.TADSetupGap}}},
	}
	if text := humanResult(gapView); !strings.Contains(text, "Stored setup evidence was incomplete") {
		t.Fatalf("historical schedule lost its setup gap: %s", text)
	}

}

func TestTADHistoricalCLISmoke(t *testing.T) {
	f := newCLIFixture(t)
	owner := project.ID(strings.Repeat("a", 64))
	stop := f.startDaemon(t, "daemon")
	successJSON[tracking.Project](t, f, "project", "create", "--project-id", string(owner), "--name", "Monitoring history")
	task := successJSON[tracking.Task](t, f, "task", "create", "--project-id", string(owner), "--title", "New card")
	scope := []string{"--project-id", string(owner), "--task-id", string(task.ID)}
	list := append([]string{"tad", "list"}, scope...)
	empty := successJSON[tracking.TADView](t, f, list...)
	if empty.TaskID != task.ID || empty.TaskRevision != task.Revision || empty.Schedule != nil || empty.Plan != nil || len(empty.Attempts) != 0 {
		t.Fatalf("new cards fabricated monitoring: %+v", empty)
	}
	stop(syscall.SIGTERM)

	// The peer represents a read-only response from historical storage. Keep
	// subject and page validation in the real CLI and daemon client.
	at := time.Date(2026, 1, 20, 15, 0, 0, 0, time.UTC)
	head := strings.Repeat("f", 40)
	pull := scm.PullRequest{Repository: scm.Repository{Owner: "fixture", Name: "project", ID: 12}, Number: 4}
	schedule := tracking.TADSchedule{
		Subject: tracking.DeliverySubject{Provider: "github", Owner: owner, Task: task.ID, Pull: pull,
			PullID: 22, Head: head, MergedRevision: head},
		DeploymentID: "historical-rollout", Attempt: tracking.RunID("run_" + strings.Repeat("a", 32)), PlanVersion: 1,
		Anchor: at, AnchorSource: "actual_deployment", ConfirmedAt: at, CreatedAt: at,
		Offsets: []int64{0}, Jobs: []tracking.TADJob{{State: tracking.TADSkipped, Revision: 3, Decision: 2, Due: at, Intent: at}},
	}
	sum := sha256.Sum256([]byte(string(schedule.Attempt) + "/0000000000000001"))
	schedule.ID = hex.EncodeToString(sum[:16])
	source := tracking.TADSource{ReleasePlan: tracking.PlanVersion{ArtifactID: tracking.ArtifactID(strings.Repeat("b", 32)), Version: 1}, ReleaseDecision: 1}
	schedule.Source = source
	plan := tracking.TADPlan{
		ProjectID: owner, TaskID: task.ID, Version: 1, TaskRevision: 2, At: at,
		TADPlanInput: tracking.TADPlanInput{Source: source, Actor: "Archived reviewer", Instructions: "Archive-only evidence",
			Checks: []tracking.TADCheck{{ID: "health", Service: "api", Command: "./health.sh", Expected: "ok", Defect: "probe_failed"}}},
	}
	historical := tracking.TADView{ProjectID: owner, TaskID: task.ID, TaskRevision: task.Revision, PlanVersion: 1,
		Source: source, Plan: &plan, Schedule: &schedule, BlockedReason: "Monitoring schedule is superseded.",
		ExecutionGap: "Retained execution gap."}
	decision := tracking.TADDecision{ProjectID: owner, TaskID: task.ID, ScheduleID: schedule.ID, Window: 1, Version: 1,
		DecidedAt: at, DueAt: at, IntentAt: at.Add(time.Minute), InboxID: tracking.InboxID(strings.Repeat("c", 32)),
		TADDecisionInput: tracking.TADDecisionInput{Action: tracking.TADReschedule, Actor: "Archived reviewer", Revision: 2, At: at.Add(time.Minute)}}
	if !historical.Valid() || !decision.Valid() {
		t.Fatalf("invalid archival fixture: %+v   %+v", historical, decision)
	}
	peer, listener := f.withPeer(t, "tad-archive")
	reply := func(method string, value any) func(*net.UnixConn, requestFrame) error {
		return func(conn *net.UnixConn, req requestFrame) error {
			if req.Method != method || req.Params["project_id"] != string(owner) || req.Params["task_id"] != string(task.ID) ||
				req.Params["schedule_id"] != schedule.ID || method == "tad.history" && req.Params["window"] != float64(1) {
				return fmt.Errorf("unexpected request for stored monitoring: %+v", req)
			}
			body, err := jsonv2.Marshal(map[string]any{"version": 1, "result": value})
			if err != nil {
				return err
			}
			_, err = conn.Write(append(body, '\n'))
			return err
		}
	}
	done := servePeer(t, listener, reply("tad.inspect", historical),
		reply("tad.history", tracking.Page[tracking.TADDecision]{Items: []tracking.TADDecision{decision}}))
	view := peer.call(t, append(list, "--schedule-id", schedule.ID)...)
	for _, want := range []string{schedule.ID, schedule.DeploymentID, "Window 1 skipped", "Archive-only evidence",
		"probe_failed", "Monitoring schedule is superseded.", "Retained execution gap."} {
		if view.code != 0 || !strings.Contains(view.out, want) {
			t.Errorf("archive view missing %q: %+v", want, view)
		}
	}
	history := append(append([]string{"tad", "history"}, scope...), "--schedule-id", schedule.ID, "--window", "1")
	result := peer.call(t, history...)
	if result.code != 0 || !strings.Contains(result.out, "reschedule decision 1") || !strings.Contains(result.out, "Requested observation time") {
		t.Fatalf("archived monitoring decisions = %+v", result)
	}
	done()
}
