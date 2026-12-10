package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/contribyard/shipit/internal/tracking"
)

func TestOverviewInteractionCLISmoke(t *testing.T) {
	f := newCLIFixture(t)
	stop := f.startDaemon(t, "daemon")
	defer stop(syscall.SIGTERM)
	owner := strings.Repeat("a", 64)
	scope := func(args ...string) []string { return append(args, "--project-id", owner) }
	successJSON[tracking.Project](t, f, scope("project", "create", "--name", "Interaction Fixture")...)
	task := successJSON[tracking.Task](t, f, scope("task", "create", "--title", "Decision card", "--original-report", "Immutable original")...)
	entry := successJSON[tracking.InboxEntry](t, f, scope("inbox", "create", "--kind", "decision", "--message",
		"Inspect this decision", "--task-id", string(task.ID), "--action-hint", "Untrusted hint \x1b[50m")...)
	get := func() tracking.InboxEntry {
		return successJSON[tracking.InboxEntry](t, f, scope("inbox", "get", "--entry-id", string(entry.ID))...)
	}
	// Outside a registered worktree, bare shipit opens the project picker.
	cmd := f.command(t)
	expect, send, _, wait := runOverviewTTY(t, cmd)
	expect("Interaction Fixture")
	send("\x1b[B\r")
	expect("Decision card")
	send("\r")
	expect("Original report")
	expect("Immutable original")
	send("\x1b")
	expect("Backlog 1")
	send("i")
	expect("Inspect this decision")
	send("\r")
	expect("Untrusted hint")
	if got := get(); !reflect.DeepEqual(got, entry) {
		t.Fatalf("viewing inbox changed entry: %+v", got)
	}
	send("a")
	expect("Acknowledge read")
	send("\r")
	expect("Actor (audit label)")
	send("overview tester\r")
	expect("confirm")
	send("y")
	expect("Decision recorded")
	read := get()
	if read.Read == nil || read.Read.Actor != "overview tester" || read.Resolution != nil || read.Revision != 2 {
		t.Fatalf("acknowledgement was not independent: %+v", read)
	}
	send("a")
	expect("Resolve · acknowledged")
	send("\r")
	expect("Actor (audit label)")
	send("new resolver\r")
	expect("Resolution note")
	send("reviewed here\r")
	expect("confirm")
	successJSON[tracking.InboxEntry](t, f, scope("inbox", "resolve", "--entry-id", string(entry.ID), "--revision", "2",
		"--actor", "other actor", "--disposition", "dismissed")...)
	send("y")
	expect("Review refreshed evidence and choose again.")
	resolved := get()
	if resolved.Revision != 3 || resolved.Resolution == nil || resolved.Resolution.Actor != "other actor" ||
		resolved.Resolution.Disposition != tracking.InboxDismissed || resolved.Read == nil || *resolved.Read != *read.Read {
		t.Fatalf("stale resolution modified current entry: %+v", resolved)
	}
	send("q")
	wait(0)
}

func TestOverviewLegacyReleaseKeepsCurrentGraph(t *testing.T) {
	f := newCLIFixture(t)
	stop := f.startDaemon(t, "daemon")
	defer stop(syscall.SIGTERM)
	owner := strings.Repeat("a", 64)
	successJSON[tracking.Project](t, f, "project", "create", "--project-id", owner, "--name", "Legacy project")
	task := successJSON[tracking.Task](t, f, "task", "create", "--project-id", owner, "--title", "Legacy task",
		"--original-report", "Original scope")
	scope := func(args ...string) []string {
		return append(args, "--project-id", owner, "--task-id", string(task.ID))
	}
	for _, step := range []tracking.WorkflowStep{tracking.QueueShaping, tracking.StartShaping, tracking.AwaitShapingDecision} {
		task = successJSON[tracking.Task](t, f, scope("task", "workflow", "step",
			"--revision", strconv.FormatUint(task.Revision, 10), "--step", string(step))...)
	}
	planFile := filepath.Join(t.TempDir(), "plan.md")
	sessionOK(t, os.WriteFile(planFile, []byte("Legacy reviewed plan contents"), 0600))
	plan := successJSON[tracking.ArtifactVersion](t, f, scope("task", "artifact", "create",
		"--title", "Legacy plan", "--input", planFile)...)
	expect, send, _, wait := runOverviewTTY(t, f.command(t))
	expect("Legacy project")
	send("\x1b[B\r")
	expect("live · as of")
	// The board opens on the Overview tab, where the only card is selected.
	expect(task.Title)
	send("\r")
	expect("Original report")
	send("\t\t")
	expect(plan.Title)
	send("\r")
	expect("Legacy reviewed plan contents")
	send("a")
	expect("Release reviewed plan")
	send("\r")
	expect("Actor (audit label)")
	send("legacy reviewer\r")
	expect("Reviewed source commit")
	send("\r")
	expect("confirm")
	send("y")
	expect("Decision recorded")
	got := successJSON[tracking.Task](t, f, scope("task", "get")...)
	if got.Phase != tracking.PhaseBuild || got.Status != tracking.StatusQueued || got.DecisionVersion != 1 {
		t.Fatalf("reviewed legacy task did not enter Build: %+v", got)
	}
	send("q")
	wait(0)
}

func TestOverviewNativeAndReleaseCLISmoke(t *testing.T) {
	f, task, repo, commit, marker, stop := investigationCLIFixture(t)
	defer stop(syscall.SIGTERM)
	owner := string(task.ProjectID)
	status := func() tracking.NativeStatus {
		return successJSON[tracking.NativeStatus](t, f, "session", "status", "--project-id", owner, string(task.ID))
	}
	original := status()
	if original.Last != nil || len(original.Candidates) != 1 {
		t.Fatalf("fixture did not leave one verified candidate: %+v", original)
	}
	ready := func() (*exec.Cmd, func(string), func(string), func(int)) {
		t.Helper()
		// The registered worktree selects its project automatically.
		cmd := f.command(t)
		cmd.Dir = repo
		expect, send, _, wait := runOverviewTTY(t, cmd)
		expect("live · as of")
		expect(task.Title)
		send("\r")
		expect("Original report")
		send("\t\t\t\t\t")
		expect(string(original.Candidates[0]))
		send("a")
		expect("Open native session")
		send("\r")
		expect("confirm")
		return cmd, expect, send, wait
	}
	_, expect, send, wait := ready()
	_, duplicateExpect, duplicateSend, duplicateWait := ready()
	_, staleExpect, staleSend, staleWait := ready()
	send("y")
	expect("Same investigation conversation")
	held := status()
	if held.Last == nil || !held.Last.Held() || held.Last.RunID != original.Candidates[0] {
		t.Fatalf("handoff did not hold the exact run: %+v", held)
	}
	duplicateSend("y")
	duplicateExpect("Native ownership is held")
	duplicateSend("q")
	duplicateWait(0)
	send("Human reviewed the plan\n")
	expect("Native session returned")
	expect("exited")
	exited := status()
	if exited.Last == nil || exited.Last.AttemptID != held.Last.AttemptID ||
		exited.Last.ExitCode == nil || *exited.Last.ExitCode != 0 || exited.Last.Held() {
		t.Fatalf("normal handoff did not finish the same attempt: %+v", exited)
	}
	staleSend("y")
	staleExpect("Subject changed")
	staleSend("q")
	staleWait(0)
	send("q")
	wait(0)

	_, expect, send, wait = ready()
	send("y")
	expect("Same investigation conversation")
	send("Provider fails this input\n")
	expect("native provider exited with status")
	send("q")
	wait(0)

	cmd, expect, send, wait := ready()
	send("y")
	expect("Same investigation conversation")
	sessionOK(t, cmd.Process.Signal(syscall.SIGQUIT))
	expect("Outcome uncertain")
	send("q")
	wait(0)

	cmd, expect, send, wait = ready()
	send("y")
	expect("Same investigation conversation")
	sessionOK(t, cmd.Process.Signal(os.Interrupt))
	wait(130)
	if launches, err := os.ReadFile(marker); err != nil || string(launches) != "batch\n" {
		t.Fatalf("native continuation started another batch %q, %v", launches, err)
	}

	// Pause new managed runs while verifying the explicit release receipt.
	pause := successJSON[tracking.ExecutionControl](t, f, "project", "execution", "pause",
		"--project-id", owner, "--revision", "1", "--actor", "fixture")
	if pause.State != tracking.ExecutionPaused {
		t.Fatalf("unable to isolate release from scheduler: %+v", pause)
	}
	scope := handoffScope(repo, task.ID)
	plan := uploadHandoffPlan(t, f, scope, "Only this exact plan was reviewed")
	page := successJSON[tracking.Page[tracking.ArtifactVersion]](t, f, scopedHandoff(scope, "task", "artifact", "list")...)
	planIndex := slices.IndexFunc(page.Items, func(v tracking.ArtifactVersion) bool { return v.ID == plan.ID })
	if planIndex < 0 || planIndex >= 8 {
		t.Fatalf("plan unavailable on fixture artifact page: %+v", page)
	}
	cmd = f.command(t)
	cmd.Dir = repo
	expect, send, _, wait = runOverviewTTY(t, cmd)
	expect("live · as of")
	// The board opens on the Overview tab, where the only card is selected.
	expect(task.Title)
	send("\r")
	expect("Original report")
	send("\t\t")
	expect(plan.Title)
	send(strings.Repeat("\x1b[B", planIndex) + "\r")
	expect("Only this exact plan was reviewed")
	confirmRelease := func() {
		t.Helper()
		send("a")
		expect("Release reviewed plan")
		send("\r")
		expect("Actor (audit label)")
		send("interactive reviewer\r")
		expect("Reviewed source commit")
		send(commit + "\r")
		expect("confirm")
	}
	confirmRelease()
	nextPlanFile := filepath.Join(t.TempDir(), "reviewed.md")
	sessionOK(t, os.WriteFile(nextPlanFile, []byte("Reviewed successor plan"), 0600))
	plan = successJSON[tracking.ArtifactVersion](t, f, scopedHandoff(scope, "task", "artifact", "append",
		"--artifact-id", string(plan.ID), "--input", nextPlanFile, "--title", "Second reviewed version")...)
	send("y")
	expect("Review refreshed evidence and choose again.")
	current := successJSON[tracking.Task](t, f, scopedHandoff(scope, "task", "get")...)
	if current.Revision != task.Revision || current.DecisionVersion != task.DecisionVersion || current.Phase != tracking.PhaseShaping {
		t.Fatalf("stale artifact decision changed the task: %+v", current)
	}
	send("\x1b")
	expect("›\x1b[m Reviewed plan")
	send("r")
	expect(plan.Title)
	// The previous version disappeared from the refreshed page. Select the
	// current version explicitly after the selection becomes empty.
	send(strings.Repeat("\x1b[B", planIndex+1) + "\r")
	expect("Reviewed successor plan")
	confirmRelease()
	send("y")
	expect("Decision recorded")
	released := successJSON[tracking.HumanDecision](t, f, scopedHandoff(scope, "task", "decision", "get", "--version", "1")...)
	if released.Actor != "interactive reviewer" || released.ReviewedRevision != task.Revision ||
		released.Plan != (tracking.PlanVersion{ArtifactID: plan.ID, Version: plan.Version}) ||
		released.Handoff == nil || released.Handoff.SourceCommit != commit {
		t.Fatalf("release lost the displayed source or plan: %+v", released)
	}
	send("q")
	wait(0)
}
