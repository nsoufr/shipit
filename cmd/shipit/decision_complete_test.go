package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/contribyard/shipit/internal/daemon"
	"github.com/contribyard/shipit/internal/tracking"
)

// jsonErrorMessage checks a JSON error and returns its message.
func jsonErrorMessage(t *testing.T, got cliResult, exitCode int, errorCode string) string {
	t.Helper()
	jsonError(t, got, exitCode, errorCode)
	var envelope struct{ Error struct{ Message string } }
	if err := json.Unmarshal([]byte(got.errOut), &envelope); err != nil {
		t.Fatal(err)
	}
	return envelope.Error.Message
}

// The user's two real cases: work delivered outside Shipit by direct commits
// on main left a stopped shaping task without a plan and a stopped Build task
// with a selected plan.
func TestStoppedTaskDecisionsCLI(t *testing.T) {
	f := newCLIFixture(t)
	f.startDaemon(t, "daemon")
	owner := strings.Repeat("c", 64)
	successJSON[tracking.Project](t, f, "project", "create", "--project-id", owner, "--name", "Outside work")
	create := func(name string) tracking.Task {
		return successJSON[tracking.Task](t, f, "task", "create", "--project-id", owner, "--title", name, "--original-report", "Report for "+name)
	}
	args := func(group, action string, task tracking.Task, options ...string) []string {
		return append([]string{"task", group, action, "--project-id", string(task.ProjectID), "--task-id", string(task.ID)}, options...)
	}
	at := func(task tracking.Task, revision uint64, action string, subjects ...string) []string {
		return args("decision", action, task, append([]string{"--revision", strconv.FormatUint(revision, 10), "--actor", "Nando"}, subjects...)...)
	}
	decision := func(task tracking.Task, action string, subjects ...string) []string {
		return at(task, task.Revision, action, subjects...)
	}
	step := func(task tracking.Task, step tracking.WorkflowStep, options ...string) tracking.Task {
		return successJSON[tracking.Task](t, f, args("workflow", "step", task, append([]string{"--revision", strconv.FormatUint(task.Revision, 10), "--step", string(step)}, options...)...)...)
	}
	shape := func(task tracking.Task) tracking.Task {
		for _, s := range []tracking.WorkflowStep{tracking.QueueShaping, tracking.StartShaping, tracking.AwaitShapingDecision} {
			task = step(task, s)
		}
		return task
	}
	record := func(argv []string) daemon.DecisionReceipt {
		t.Helper()
		return successJSON[daemon.DecisionReceipt](t, f, argv...)
	}
	failure := func(code int, name string, argv []string) string {
		t.Helper()
		return jsonErrorMessage(t, f.call(t, append([]string{"--json"}, argv...)...), code, name)
	}
	note := []string{"--note", "Delivered by direct commits on main.", "--commit", strings.Repeat("A", 40), "--commit", "abc1234"}

	// Shaping task without a plan: return to shaping, or complete.
	shaping := record(decision(shape(create("Shaping")), "stop")).Task
	if msg := failure(4, "decision_stopped", decision(shaping, "stop")); !strings.Contains(msg, "already stopped by decision 1") ||
		!strings.Contains(msg, "return-to-shaping, complete") {
		t.Fatalf("stopped message %q", msg)
	}
	if msg := failure(6, "decision_revision", at(shaping, shaping.Revision-1, "return-to-shaping")); !strings.Contains(msg,
		"is at revision "+strconv.FormatUint(shaping.Revision, 10)+", not "+strconv.FormatUint(shaping.Revision-1, 10)) {
		t.Fatalf("revision message %q", msg)
	}
	reopened := record(decision(shaping, "return-to-shaping"))
	if reopened.Task.Phase != tracking.PhaseShaping || reopened.Task.Status != tracking.StatusWaitingForUser || reopened.Task.Stopped || !reopened.Decision.Reopened {
		t.Fatalf("reopened = %#v", reopened)
	}
	again := record(decision(reopened.Task, "stop")).Task
	completed := record(decision(again, "complete", note...))
	if !completed.Task.CompletedOutside() || completed.Decision.Note != "Delivered by direct commits on main." ||
		completed.Decision.Commits.List()[0] != strings.Repeat("a", 40) || completed.Decision.Commits.List()[1] != "abc1234" {
		t.Fatalf("completed = %#v", completed)
	}
	if msg := failure(4, "decision_state", decision(completed.Task, "stop")); !strings.Contains(msg, "stop is not allowed from ship/complete (completed outside Shipit). Allowed: return-to-shaping.") {
		t.Fatalf("state message %q", msg)
	}
	if got := f.call(t, decision(completed.Task, "repair")...); got.code != 4 || !strings.Contains(got.errOut, "repair is not allowed from ship/complete") {
		t.Fatalf("human state message %#v", got)
	}
	record(decision(completed.Task, "return-to-shaping"))

	// Build task with a selected plan: complete names the plan until passed.
	build := shape(create("Build"))
	planPath := filepath.Join(f.root, "outside-plan.txt")
	if err := os.WriteFile(planPath, []byte("Reviewed plan\n"), 0600); err != nil {
		t.Fatal(err)
	}
	artifact := successJSON[tracking.ArtifactVersion](t, f, args("artifact", "create", build, "--title", "Plan", "--input", planPath)...)
	plan := []string{"--plan-artifact-id", string(artifact.ID), "--plan-version", "1"}
	build = record(decision(build, "release", plan...)).Task
	build = step(build, tracking.StartBuild, plan...)
	if msg := failure(4, "decision_state", decision(build, "complete", note...)); !strings.Contains(msg, "complete is not allowed from build/running. Allowed: return-to-shaping, stop.") {
		t.Fatalf("running message %q", msg)
	}
	if msg := failure(6, "decision_plan", decision(build, "stop")); !strings.Contains(msg, "has plan "+string(artifact.ID)+" version 1 selected; pass --plan-artifact-id "+string(artifact.ID)+" --plan-version 1") {
		t.Fatalf("plan message %q", msg)
	}
	build = record(decision(build, "stop", plan...)).Task
	if msg := failure(6, "decision_plan", decision(build, "complete", note...)); !strings.Contains(msg, "--plan-artifact-id "+string(artifact.ID)+" --plan-version 1") {
		t.Fatalf("plan message %q", msg)
	}
	if msg := failure(6, "decision_pr", decision(build, "complete", append(append([]string{"--pr-id", "repo#1", "--pr-head", "h"}, plan...), note...)...)); !strings.Contains(msg, "has no linked PR; omit --pr-id and --pr-head") {
		t.Fatalf("PR message %q", msg)
	}
	done := record(decision(build, "complete", append(plan, note...)...))
	if !done.Task.CompletedOutside() || done.Task.Plan.ArtifactID != artifact.ID || done.Task.Delivery.State != "" {
		t.Fatalf("completed build = %#v", done)
	}
	failure(2, "invalid_arguments", decision(done.Task, "complete"))
	failure(4, "invalid_input", decision(create("Commits"), "complete", "--note", "done", "--commit", "not-a-sha"))
	history := successJSON[tracking.Page[tracking.HumanDecision]](t, f, args("decision", "list", done.Task)...)
	if len(history.Items) != 3 || history.Items[2].Action != tracking.Complete {
		t.Fatalf("history = %#v", history)
	}
}

// Every refusal has a stable code, an exit class and a message naming the
// task's current subjects, in human and JSON output.
func TestDecisionRefusalMessages(t *testing.T) {
	plan := tracking.PlanVersion{ArtifactID: "plan-x", Version: 3}
	pr := tracking.PRRevision{Identity: "repo#4", Revision: "head-y"}
	task := tracking.Task{ID: "task-1", Revision: 8, DecisionVersion: 2, Phase: tracking.PhaseBuild, Status: tracking.StatusFailed, Plan: plan, PR: pr,
		Delivery: tracking.DeliveryOutcome{DeploymentID: "deploy-1"}}
	read := func() (tracking.Task, error) { return task, nil }
	input := tracking.DecisionInput{Action: tracking.ReturnToShaping, Plan: tracking.PlanVersion{ArtifactID: "plan-x", Version: 2}}
	want := map[string]string{
		"decision_revision":      "Task task-1 is at revision 8, not 7.",
		"decision_stopped":       "Task task-1 is already stopped by decision 2. Allowed: return-to-shaping, complete.",
		"decision_state":         "return-to-shaping is not allowed from build/failed. Allowed: repair, return-to-shaping, stop, complete.",
		"decision_plan":          "Task task-1 has plan plan-x version 3 selected; pass --plan-artifact-id plan-x --plan-version 3.",
		"decision_plan_stale":    "Plan plan-x version 2 is not that artifact's current version.",
		"decision_pr":            "Task task-1 has PR repo#4 at head head-y; pass --pr-id repo#4 --pr-head head-y.",
		"decision_claim_held":    "A run holds task task-1's execution claim in build/failed",
		"decision_delivered":     "confirmed delivery (deployment deploy-1)",
		"decision_children":      "shipit task relationship get lists them",
		"claim_not_held":         "nothing to release",
		"claim_release_recorded": "already recorded for the run",
	}
	if len(want) != len(decisionRefusals) {
		t.Fatalf("untested refusals: %d of %d", len(want), len(decisionRefusals))
	}
	for _, refusal := range decisionRefusals {
		current := task
		if refusal.Code == "decision_stopped" {
			current.Stopped, current.Status = true, tracking.StatusBlocked
		}
		got := decisionProblem(func() (tracking.Task, error) { return current, nil }, 7, input, errors.Join(tracking.ErrConflict, refusal.err))
		p := diagnose(got)
		if p.Code != refusal.Code || p.exit != refusal.exit || !strings.Contains(p.Message, want[refusal.Code]) {
			t.Fatalf("%s: %#v", refusal.Code, p)
		}
		var human, structured strings.Builder
		if writeProblem(&human, p, false, nil) != nil || writeProblem(&structured, p, true, nil) != nil {
			t.Fatal("write failed")
		}
		if human.String() != "shipit: "+p.Message+"\n" || !strings.Contains(structured.String(), `"code":"`+refusal.Code+`"`) {
			t.Fatalf("%s output %q %q", refusal.Code, human.String(), structured.String())
		}
		// Without the task, the static message still names the cause.
		static := decisionProblem(func() (tracking.Task, error) { return tracking.Task{}, tracking.ErrNotFound }, 7, input, refusal.err)
		if static != refusal.problem {
			t.Fatalf("%s static = %#v", refusal.Code, static)
		}
		if diagnose(refusal.err) != refusal.problem {
			t.Fatalf("%s diagnose = %#v", refusal.Code, diagnose(refusal.err))
		}
	}
	// Without a selected plan or linked PR, the subjects must be omitted.
	bare := tracking.Task{ID: "task-2"}
	for code, text := range map[error]string{tracking.ErrDecisionPlan: "has no plan selected; omit", tracking.ErrDecisionPR: "has no linked PR; omit"} {
		if got := decisionProblem(func() (tracking.Task, error) { return bare, nil }, 1, input, code); !strings.Contains(got.Error(), text) {
			t.Fatalf("bare %v: %v", code, got)
		}
	}
	completed := tracking.Task{ID: "task-3", Phase: tracking.PhaseShip, Status: tracking.StatusComplete, DecisionVersion: 1}
	if got := decisionProblem(func() (tracking.Task, error) { return completed, nil }, 1, input, tracking.ErrDecisionState); !strings.Contains(got.Error(),
		"from ship/complete (completed outside Shipit). Allowed: return-to-shaping.") {
		t.Fatalf("completed: %v", got)
	}
	if got := decisionProblem(read, 1, input, nil); got != nil {
		t.Fatal(got)
	}
	if got := decisionProblem(read, 1, input, tracking.ErrConflict); got != tracking.ErrConflict {
		t.Fatal(got)
	}
	if allowedNames(tracking.Task{Phase: tracking.PhaseShip, Status: tracking.StatusComplete, ExternalReview: true}) != "none" {
		t.Fatal("external completed task allows a decision")
	}
}
