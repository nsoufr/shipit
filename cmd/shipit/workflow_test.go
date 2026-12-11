package main

import (
	"bytes"
	"encoding/json"
	"net"
	"os/exec"
	"path/filepath"
	"reflect"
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
	var graphWrites int
	for _, event := range events {
		var audit tracking.AuditEvent
		if event.Namespace != "tracking" || json.Unmarshal(event.Data, &audit) != nil {
			t.Fatalf("unexpected event = %#v", event)
		}
		switch audit.Kind {
		case "task.parent_changed", "task.dependency_added", "task.dependency_removed":
			graphWrites++

		}
	}
	if graphWrites != 6 {
		t.Fatalf("expected six committed graph changes, got %d", graphWrites)
	}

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
	for _, group := range []string{"decision", "relationship"} {
		if got := localCall("task", group, "--help"); got.code != 0 || !strings.Contains(got.out, "task "+group) {
			t.Fatalf("%s help = %#v", group, got)
		}
	}
	if got := localCall("task", "decision", "release-claim", "--help"); got.code != 0 || !strings.Contains(got.out, "--confirm-live") {
		t.Fatalf("release-claim help omitted operator attestation: %+v", got)
	}
	for _, options := range [][]string{
		{"task", "workflow", "unknown"},
		{"task", "workflow", "step", "--project-id", owner, "--revision", "1", "--step", "shaping_queued"},
		args("relationship", "attach"),
		args("relationship", "get", "--project-id", owner),
		args("relationship", "get", "--repo", "."),
		args("relationship", "detach", "--expected-parent-id="),
		args("relationship", "remove-dependency", "--prerequisite-id", "--task-id"),
		{"task", "workflow", "create-external-review", "--project-id", owner, "--pr-id", "repo#1", "--pr-head", "head"},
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
	)
	peerError(1, "protocol_error", args("decision", "get", "--version", "1")...)
	served()
	invalidSettings := peer
	invalidSettings.config = filepath.Join(peer.root, "missing", "config")
	jsonError(t, peer.call(t, "--json", "--runtime-dir", "relative", "task", "decision", "list", "--project-id", owner, "--task-id", task), 1, "unsafe_path")
	jsonError(t, invalidSettings.call(t, "--json", "task", "decision", "list", "--repo", peer.root, "--task-id", task), 1, "project_discovery")
}

func TestGenericSplitCLI(t *testing.T) {
	f := newCLIFixture(t)
	stop := f.startDaemon(t, "daemon")
	defer stop(syscall.SIGTERM)
	owner := strings.Repeat("a", 64)
	successJSON[tracking.Project](t, f, "project", "create", "--project-id", owner, "--name", "Split fixture")
	parent := successJSON[tracking.Task](t, f, "task", "create", "--project-id", owner,
		"--title", "Parent card", "--phase", "qa")
	scope := []string{"--project-id", owner, "--task-id", string(parent.ID)}
	split := func(id, title, revision string) []string {
		base := []string{"task", "split", "--revision", revision, "--child-id", id,
			"--title", title, "--scope", "Independent scope", "--actor", "split operator"}
		return append(base, scope...)
	}
	failure := func(args []string, code int, reason string) {
		t.Helper()
		jsonError(t, f.call(t, append([]string{"--json"}, args...)...), code, reason)
	}
	childID := strings.Repeat("1", 32)
	request := split(childID, "Child card", "1")
	evidence := strings.Repeat("2", 32)
	failure(append(append([]string{}, request...), "--plan-artifact-id", evidence), 2, "invalid_arguments")
	failure(append(append([]string{}, request...), "--plan-version", "3"), 2, "invalid_arguments")
	failure(split(childID, "Child card", "2"), 6, "conflict")
	failure(split(string(parent.ID), "Invalid self-split", "1"), 2, "invalid_arguments")
	child := successJSON[tracking.SplitReceipt](t, f, request...)
	if child.ParentID != parent.ID || child.Task.ID != tracking.TaskID(childID) || child.Task.Status != tracking.StatusQueued ||
		child.Task.Phase != parent.Phase || child.Task.OriginalReport != "Independent scope" ||
		child.Task.Split.Actor != "split operator" || child.Task.Split.SharedPlan != (tracking.PlanVersion{}) {
		t.Fatalf("unexpected generic split: %+v", child)
	}
	human := f.call(t, request...)
	if human.code != 0 || !strings.Contains(human.out, "Current parent: "+string(parent.ID)) {
		t.Fatalf("split replay hid its parent: %+v", human)
	}
	failure(split(childID, "Changed child", "1"), 6, "conflict")
	withPlan := append(split(strings.Repeat("3", 32), "Child with provenance", "1"),
		"--plan-artifact-id", evidence, "--plan-version", "3")
	provenance := successJSON[tracking.SplitReceipt](t, f, withPlan...)
	if provenance.Task.Split.SharedPlan != (tracking.PlanVersion{ArtifactID: tracking.ArtifactID(evidence), Version: 3}) ||
		provenance.Task.Phase != parent.Phase || provenance.Task.Status != tracking.StatusQueued {
		t.Fatalf("optional plan reference changed phase or lost provenance: %+v", provenance)
	}
	human = f.call(t, withPlan...)
	if human.code != 0 || !strings.Contains(human.out, "Shared plan: "+evidence+" (version 3)") {
		t.Fatalf("split replay hid plan provenance: %+v", human)
	}
	current := successJSON[tracking.Task](t, f, append([]string{"task", "get"}, scope...)...)
	if !reflect.DeepEqual(current, parent) {
		t.Fatalf("splitting rewrote the parent: %+v", current)
	}
}
