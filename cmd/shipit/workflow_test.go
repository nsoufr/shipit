package main

import (
	"bytes"
	"encoding/json"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/contribyard/shipit/internal/daemon"
	"github.com/contribyard/shipit/internal/store"
	"github.com/contribyard/shipit/internal/tracking"
)

func TestTaskWorkflowCLISmoke(t *testing.T) {
	f := newCLIFixture(t)
	stop := f.startDaemon(t, "daemon")
	owner := strings.Repeat("a", 64)
	other := strings.Repeat("b", 64)
	successJSON[tracking.Project](t, f, "project", "create", "--project-id", owner, "--name", "Workflow")
	successJSON[tracking.Project](t, f, "project", "create", "--project-id", other, "--name", "Other")
	create := func(owner, name string) tracking.Task {
		return successJSON[tracking.Task](t, f, "task", "create", "--project-id", owner,
			"--title", name, "--original-report", "Report for "+name)
	}
	task, parent, second, foreign := create(owner, "Task"), create(owner, "Parent"), create(owner, "Second"), create(other, "Foreign")
	args := func(group, action string, task tracking.Task, options ...string) []string {
		return append([]string{"task", group, action, "--project-id", string(task.ProjectID), "--task-id", string(task.ID)}, options...)
	}
	invalid := func(code int, name string, options ...string) {
		t.Helper()
		jsonError(t, f.call(t, append([]string{"--json"}, options...)...), code, name)
	}
	showTask := func(task tracking.Task) tracking.Task {
		return successJSON[tracking.Task](t, f, "task", "get", "--project-id", string(task.ProjectID), "--task-id", string(task.ID))
	}
	graph := func(task tracking.Task) tracking.TaskRelationships {
		return successJSON[tracking.TaskRelationships](t, f, args("relationship", "get", task)...)
	}
	attach := args("relationship", "attach", task, "--parent-id", string(parent.ID))
	ack := successJSON[daemon.RelationshipChange](t, f, attach...)
	if ack.ProjectID != task.ProjectID || ack.TaskID != task.ID || ack.ParentID != parent.ID ||
		ack.ExpectedParentID != "" || ack.Action != "relationship.attach" {
		t.Fatalf("relationship acknowledgement = %#v", ack)
	}
	if got := f.call(t, attach...); got.code != 0 || !strings.Contains(got.out, "relationship.attach") {
		t.Fatalf("human relationship receipt = %#v", got)
	}
	if got := f.call(t, args("relationship", "get", task)...); got.code != 0 || !strings.Contains(got.out, string(parent.ID)) {
		t.Fatalf("human relationship snapshot = %#v", got)
	}
	invalid(5, "not_found", args("relationship", "attach", task, "--parent-id", string(foreign.ID))...)
	invalid(4, "cycle", args("relationship", "add-dependency", task, "--prerequisite-id", string(parent.ID))...)
	invalid(6, "conflict", args("relationship", "detach", task, "--expected-parent-id", string(second.ID))...)
	reparent := args("relationship", "reparent", task, "--expected-parent-id", string(parent.ID), "--parent-id", string(second.ID))
	successJSON[daemon.RelationshipChange](t, f, reparent...)
	if got := f.call(t, reparent...); got.code != 0 || !strings.Contains(got.out, string(parent.ID)) || !strings.Contains(got.out, string(second.ID)) {
		t.Fatalf("human reparent receipt = %#v", got)
	}
	detach := args("relationship", "detach", task, "--expected-parent-id", string(second.ID))
	for range 2 {
		successJSON[map[string]any](t, f, detach...)
	}
	depend := args("relationship", "add-dependency", task, "--prerequisite-id", string(second.ID))
	remove := args("relationship", "remove-dependency", task, "--prerequisite-id", string(second.ID))
	if got := f.call(t, depend...); got.code != 0 || !strings.Contains(got.out, string(second.ID)) {
		t.Fatalf("human dependency receipt = %#v", got)
	}
	if g := graph(second); !reflect.DeepEqual(g.DependentIDs, []tracking.TaskID{task.ID}) {
		t.Fatalf("dependent graph = %#v", g)
	}
	for range 2 {
		successJSON[map[string]any](t, f, remove...)
	}
	// Concurrent edits in opposite directions cannot both commit.
	raceCLI(t, f, depend, args("relationship", "add-dependency", second, "--prerequisite-id", string(task.ID)), 4)
	if got := showTask(task); !reflect.DeepEqual(got, task) {
		t.Fatalf("relationship edits changed task: %#v", got)
	}
	step := func(task tracking.Task, step tracking.WorkflowStep, options ...string) []string {
		return args("workflow", "step", task, append([]string{"--revision", strconv.FormatUint(task.Revision, 10), "--step", string(step)}, options...)...)
	}
	for _, transition := range []tracking.WorkflowStep{tracking.QueueShaping, tracking.StartShaping, tracking.AwaitShapingDecision} {
		task = successJSON[tracking.Task](t, f, step(task, transition)...)
	}
	invalid(4, "transition", step(task, tracking.StartBuild)...)
	planPath := filepath.Join(f.root, "plan.txt")
	if err := os.WriteFile(planPath, []byte("Reviewed implementation plan\n"), 0600); err != nil {
		t.Fatal(err)
	}
	artifact := successJSON[tracking.ArtifactVersion](t, f, args("artifact", "create", task, "--title", "Implementation plan", "--input", planPath)...)
	appended := successJSON[tracking.ArtifactVersion](t, f, args("artifact", "append", task, "--artifact-id", string(artifact.ID), "--title", "Reviewed plan", "--input", planPath)...)
	if appended.Version != 2 {
		t.Fatalf("appended plan version = %d", appended.Version)
	}
	reviewPath := filepath.Join(f.root, "reviewed-plan.txt")
	exported := successJSON[tracking.ArtifactVersion](t, f, args("artifact", "export", task, "--artifact-id", string(artifact.ID), "--version", "2", "--output", reviewPath)...)
	content, err := os.ReadFile(reviewPath)
	if err != nil || exported != appended || string(content) != "Reviewed implementation plan\n" {
		t.Fatalf("reviewed plan = %#v %q %v", exported, content, err)
	}
	plan := []string{"--plan-artifact-id", string(artifact.ID), "--plan-version", "2"}
	actor := "Reviewer\x1b\u202e"
	decision := func(task tracking.Task, action string, subjects ...string) []string {
		return args("decision", action, task, append([]string{"--revision", strconv.FormatUint(task.Revision, 10), "--actor", actor}, subjects...)...)
	}
	invalid(6, "decision_plan_stale", decision(task, "release", "--plan-artifact-id", string(artifact.ID), "--plan-version", "1")...)
	release := decision(task, "release", plan...)
	raceCLI(t, f, release, release, 6)
	task = showTask(task)
	if task.Plan != (tracking.PlanVersion{ArtifactID: artifact.ID, Version: 2}) || task.BuildDecisionVersion != 1 || task.Phase != tracking.PhaseBuild || task.OriginalReport != "Report for Task" {
		t.Fatalf("release = %#v", task)
	}
	invalid(6, "conflict", step(task, tracking.StartBuild)...)
	task = successJSON[tracking.Task](t, f, step(task, tracking.StartBuild, plan...)...)
	pr := []string{"--pr-id", "example/repo#9", "--pr-head", "head-one"}
	task = successJSON[tracking.Task](t, f, step(task, tracking.ReportBuildFailure, append(append([]string{}, plan...), pr...)...)...)
	if task.BuildDecisionVersion != 0 || task.Status != tracking.StatusFailed {
		t.Fatalf("build failure = %#v", task)
	}
	invalid(6, "decision_pr", decision(task, "repair", plan...)...)
	type receipt struct {
		Task     tracking.Task
		Decision tracking.HumanDecision
	}
	subjects := append(append([]string{}, plan...), pr...)
	got := successJSON[receipt](t, f, decision(task, "repair", subjects...)...)
	task = got.Task
	if got.Decision.Action != tracking.Repair || got.Decision.Version != 2 || got.Decision.Actor != actor || task.BuildDecisionVersion != 2 {
		t.Fatalf("repair = %#v", got)
	}
	observe := func(task tracking.Task, head string) []string {
		return args("workflow", "observe-pr", task, "--revision", strconv.FormatUint(task.Revision, 10), "--pr-id", pr[1], "--pr-head", head)
	}
	if same := successJSON[tracking.Task](t, f, observe(task, pr[3])...); !reflect.DeepEqual(same, task) {
		t.Fatalf("unchanged observation = %#v, want %#v", same, task)
	}
	beforeHeadChange := task
	task = successJSON[tracking.Task](t, f, observe(task, "head-two")...)
	task = successJSON[tracking.Task](t, f, observe(task, pr[3])...)
	if task.BuildDecisionVersion != 0 || task.Revision != beforeHeadChange.Revision+2 {
		t.Fatalf("head changes = %#v", task)
	}
	invalid(6, "conflict", step(beforeHeadChange, tracking.StartBuild, subjects...)...)
	invalid(6, "conflict", step(task, tracking.StartBuild, subjects...)...)
	// A later append does not supply a new reviewed plan for a withdrawal.
	successJSON[tracking.ArtifactVersion](t, f, args("artifact", "append", task, "--artifact-id", string(artifact.ID), "--title", "Future plan", "--input", planPath)...)
	got = successJSON[receipt](t, f, decision(task, "return-to-shaping", subjects...)...)
	task = got.Task
	if got.Decision.Plan.Version != 2 || task.Plan != (tracking.PlanVersion{}) || task.Phase != tracking.PhaseShaping {
		t.Fatalf("withdrawal = %#v", got)
	}

	ext := successJSON[tracking.Task](t, f, append([]string{"task", "workflow", "create-external-review", "--project-id", owner, "--title", "Outside", "--priority", "2", "--label", "outside"}, pr...)...)
	if !ext.ExternalReview || ext.Phase != tracking.PhaseQA || ext.Plan != (tracking.PlanVersion{}) {
		t.Fatalf("external review = %#v", ext)
	}
	empty := successJSON[tracking.Page[tracking.HumanDecision]](t, f, args("decision", "list", ext)...)
	if empty.Items == nil || len(empty.Items) != 0 || empty.NextCursor != "" {
		t.Fatalf("external decision history at creation = %#v", empty)
	}
	ext = successJSON[tracking.Task](t, f, step(ext, tracking.StartQA, pr...)...)
	ext = successJSON[tracking.Task](t, f, step(ext, tracking.ReportQAIncomplete, pr...)...)
	invalid(4, "decision_state", decision(ext, "repair", pr...)...)
	invalid(4, "decision_state", decision(ext, "return-to-shaping", pr...)...)
	ext = successJSON[receipt](t, f, decision(ext, "retry-qa", pr...)...).Task
	ext = successJSON[tracking.Task](t, f, step(ext, tracking.StartQA, pr...)...)
	ext = successJSON[tracking.Task](t, f, step(ext, tracking.ReportQAPass, pr...)...)
	ext = successJSON[tracking.Task](t, f, observe(ext, "head-three")...)
	if ext.Phase != tracking.PhaseQA || ext.Status != tracking.StatusQueued {
		t.Fatalf("fresh head = %#v", ext)
	}
	invalid(6, "decision_pr", decision(ext, "stop", pr...)...)
	stopOutput := f.call(t, decision(ext, "stop", "--pr-id", pr[1], "--pr-head", "head-three")...)
	assertSafeText(t, stopOutput.out)
	if stopOutput.code != 0 || !strings.Contains(stopOutput.out, "Action: stop") || !strings.Contains(stopOutput.out, "head-three") {
		t.Fatalf("human decision receipt = %#v", stopOutput)
	}
	ext = showTask(ext)
	if !ext.Stopped {
		t.Fatalf("external stop = %#v", ext)
	}
	invalid(4, "transition", observe(ext, pr[3])...)

	// Commit through the real daemon then lose the acknowledgement at the client.
	peer, listener := f.withPeer(t, "lost-workflow")
	lost := servePeer(t, listener, func(_ *net.UnixConn, req requestFrame) error {
		_, err := forwardFrame(f.run, req)
		return err
	})
	jsonError(t, peer.call(t, append([]string{"--json"}, decision(task, "stop", pr...)...)...), 7, "uncertain_write")
	lost()
	task = showTask(task)
	if !task.Stopped || task.DecisionVersion != 4 {
		t.Fatalf("lost acknowledgement state = %#v", task)
	}
	stop(syscall.SIGTERM)
	stop = f.startDaemon(t, "daemon")
	history := args("decision", "list", task, "--limit", "2")
	first := successJSON[tracking.Page[tracking.HumanDecision]](t, f, history...)
	last := successJSON[tracking.Page[tracking.HumanDecision]](t, f, append(history, "--cursor", first.NextCursor)...)
	exactArgs := args("decision", "get", task, "--version", "1")
	exact := successJSON[tracking.HumanDecision](t, f, exactArgs...)
	if len(first.Items) != 2 || len(last.Items) != 2 || first.NextCursor == "" || last.NextCursor != "" ||
		exact != first.Items[0] || exact.Action != tracking.Release || last.Items[1].Action != tracking.Stop {
		t.Fatalf("history = %#v / %#v / %#v", first, last, exact)
	}
	human := f.call(t, exactArgs...)
	assertSafeText(t, human.out)
	if human.code != 0 || !strings.Contains(human.out, "release") || !strings.Contains(human.out, string(artifact.ID)) {
		t.Fatalf("human decision = %#v", human)
	}
	if got := f.call(t, history...); got.code != 0 || !strings.Contains(got.out, "Next cursor:") {
		t.Fatalf("human decision list = %#v", got)
	}
	invalid(4, "invalid_input", args("decision", "list", ext, "--cursor", first.NextCursor)...)
	if persisted := showTask(task); !reflect.DeepEqual(persisted, task) {
		t.Fatalf("read or restart changed task: %#v", persisted)
	}
	if g := graph(task); len(g.DependencyIDs)+len(g.DependentIDs) != 1 {
		t.Fatalf("concurrent graph did not persist: %#v", g)
	}
	stop(syscall.SIGTERM)
	db, err := store.Open(filepath.Join(f.data, "shipit.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	events, err := db.Events(0, 100)
	if err != nil {
		t.Fatal(err)
	}
	var graphWrites, decisions, headChanges int
	for _, event := range events {
		var audit tracking.AuditEvent
		if event.Namespace != "tracking" || json.Unmarshal(event.Data, &audit) != nil {
			t.Fatalf("unexpected event = %#v", event)
		}
		switch audit.Kind {
		case "task.parent_changed", "task.dependency_added", "task.dependency_removed":
			graphWrites++
		case "workflow.human_decision":
			decisions++
		case "workflow.pr_revision_changed":
			headChanges++
		}
	}
	if len(events) != 34 || graphWrites != 6 || decisions != 6 || headChanges != 3 {
		t.Fatalf("audit counts = %d total, %d graph, %d decisions, %d heads", len(events), graphWrites, decisions, headChanges)
	}
	t.Log("CLI graph and workflow checks preserved original reports, exact subjects and one audit event per committed action")
	t.Log("real bbolt retained decision history after restart and one stop after the committed response was dropped")
}

func raceCLI(t *testing.T, f cliFixture, a, b []string, loser int) {
	t.Helper()
	first := f.command(t, append([]string{"--json"}, a...)...)
	second := f.command(t, append([]string{"--json"}, b...)...)
	results := make(chan cliResult, 2)
	invoke := func(cmd *exec.Cmd) {
		var result cliResult
		defer func() { results <- result }()
		result = runCommand(t, cmd)
	}
	go invoke(first)
	go invoke(second)
	x, y := <-results, <-results
	if x.code != 0 {
		x, y = y, x
	}
	if x.code != 0 || x.out == "" || x.errOut != "" || y.code != loser || y.out != "" {
		t.Fatalf("concurrent results = %#v and %#v", x, y)
	}
}

func TestTaskWorkflowCLIArgumentsAndPeerFailures(t *testing.T) {
	f := newCLIFixture(t)
	peer, listener := f.withPeer(t, "workflow-peer")
	owner := strings.Repeat("a", 64)
	task := strings.Repeat("1", 32)
	planID := strings.Repeat("2", 32)
	scope := []string{"--project-id", owner, "--task-id", task}
	args := func(group, action string, options ...string) []string {
		return append(append([]string{"task", group, action}, scope...), options...)
	}
	localCall := func(options ...string) cliResult {
		var stdout, stderr bytes.Buffer
		global := []string{"--config-dir", peer.config, "--data-dir", peer.data, "--runtime-dir", peer.run}
		code := run(t.Context(), append(global, options...), &stdout, &stderr)
		return cliResult{code: code, out: stdout.String(), errOut: stderr.String()}
	}
	for _, group := range []string{"decision", "relationship", "workflow"} {
		if got := localCall("task", group, "--help"); got.code != 0 || !strings.Contains(got.out, "task "+group) {
			t.Fatalf("%s help = %#v", group, got)
		}
	}
	if got := localCall("task", "decision", "release", "--help"); got.code != 0 || !strings.Contains(got.out, planHelp) {
		t.Fatalf("release help = %#v", got)
	}
	for _, options := range [][]string{
		{"task", "workflow", "unknown"},
		{"task", "workflow", "step", "--project-id", owner, "--revision", "1", "--step", "shaping_queued"},
		args("relationship", "attach"),
		args("relationship", "get", "--project-id", owner),
		args("relationship", "get", "--repo", "."),
		args("relationship", "detach", "--expected-parent-id="),
		args("relationship", "remove-dependency", "--prerequisite-id", "--task-id"),
		args("workflow", "step", "--revision", "1"),
		args("workflow", "step", "--step", "shaping_queued"),
		args("workflow", "step", "--revision", "0", "--step", "shaping_queued"),
		args("workflow", "step", "--revision", "1", "--step", "shaping_queued", "--plan-artifact-id", planID),
		args("workflow", "step", "--revision", "1", "--step", "shaping_queued", "--plan-artifact-id", planID, "--plan-version", "0"),
		args("workflow", "step", "--revision", "1", "--step", "build_ready"),
		args("workflow", "step", "--revision", "1", "--step", "qa_started", "--pr-id", "repo#1"),
		args("workflow", "step", "--revision", "1", "--step", "qa_started", "--pr-id=", "--pr-head", "head"),
		args("workflow", "step", "--revision", "1", "--step", "qa_started", "--phase", "ship"),
		args("workflow", "observe-pr", "--revision", "1"),
		{"task", "workflow", "create-external-review", "--project-id", owner, "--pr-id", "repo#1", "--pr-head", "head"},
		args("decision", "release", "--revision", "1", "--actor", "Operator"),
		args("decision", "repair", "--revision", "1", "--plan-artifact-id", planID, "--plan-version", "1"),
		args("decision", "retry-qa", "--revision", "1", "--actor", "Operator", "--plan-version", "1"),
		args("decision", "stop", "--revision", "1", "--actor", "Operator", "position"),
		args("decision", "get", "--version", "0"),
	} {
		t.Run(strings.Join(options, " "), func(t *testing.T) {
			jsonError(t, localCall(append([]string{"--json"}, options...)...), 2, "invalid_arguments")
		})
	}
	peerError := func(exit int, code string, options ...string) {
		t.Helper()
		jsonError(t, peer.call(t, append([]string{"--json"}, options...)...), exit, code)
	}
	for _, options := range [][]string{
		args("decision", "list", "--limit", "101"),
		args("workflow", "step", "--revision", "1", "--step", "arbitrary"),
		args("relationship", "attach", "--parent-id", task),
		args("relationship", "add-dependency", "--prerequisite-id", "invalid"),
		{"task", "decision", "list", "--project-id", owner, "--task-id", "invalid"},
	} {
		jsonError(t, localCall(append([]string{"--json"}, options...)...), 4, "invalid_input")
	}
	served := servePeer(t, listener,
		func(conn *net.UnixConn, req requestFrame) error {
			if req.Method != "decision.get" || req.Params["version"] != float64(1) {
				t.Errorf("unexpected exact history request = %#v", req)
			}
			_, err := conn.Write([]byte("{\"version\":1,\"result\":{}}\n"))
			return err
		},
		func(conn *net.UnixConn, req requestFrame) error {
			if req.Method != "decision.record" || req.Params["action"] != "stop" || req.Params["actor"] != "Operator" {
				t.Errorf("unexpected stop request = %#v", req)
			}
			_, err := conn.Write([]byte("{\"version\":1,\"result\":{\"task\":null}}\n"))
			return err
		},
	)
	peerError(1, "protocol_error", args("decision", "get", "--version", "1")...)
	peerError(7, "uncertain_write", args("decision", "stop", "--revision", "1", "--actor", "Operator")...)
	served()
	invalidSettings := peer
	invalidSettings.config = filepath.Join(peer.root, "missing", "config")
	jsonError(t, peer.call(t, "--json", "--runtime-dir", "relative", "task", "decision", "list", "--project-id", owner, "--task-id", task), 1, "unsafe_path")
	jsonError(t, invalidSettings.call(t, "--json", "task", "decision", "list", "--repo", peer.root, "--task-id", task), 1, "project_discovery")
}
