package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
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
	expect("open task")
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

func TestOverviewNativeSessionCLISmoke(t *testing.T) {
	f, task, repo, marker, stop := nativeFlowCLIFixture(t)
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
		expect("re-checks this subject")
		return cmd, expect, send, wait
	}
	_, expect, send, wait := ready()
	_, duplicateExpect, duplicateSend, duplicateWait := ready()
	_, staleExpect, staleSend, staleWait := ready()
	send("y")
	expect("Same phase skill conversation")
	held := status()
	if held.Last == nil || !held.Last.Held() || held.Last.RunID != original.Candidates[0] {
		t.Fatalf("handoff did not hold the exact run: %+v", held)
	}
	duplicateSend("y")
	duplicateExpect("Native ownership is held")
	duplicateSend("q")
	duplicateWait(0)
	send("Operator resumed the skill\n")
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
	expect("Same phase skill conversation")
	send("Provider fails this input\n")
	expect("native provider exited with status")
	send("q")
	wait(0)

	cmd, expect, send, wait := ready()
	send("y")
	expect("Same phase skill conversation")
	sessionOK(t, cmd.Process.Signal(syscall.SIGQUIT))
	expect("Outcome uncertain")
	send("q")
	wait(0)

	cmd, expect, send, wait = ready()
	send("y")
	expect("Same phase skill conversation")
	sessionOK(t, cmd.Process.Signal(os.Interrupt))
	wait(130)
	if launches, err := os.ReadFile(marker); err != nil || string(launches) != "batch\n" {
		t.Fatalf("native continuation started another batch %q, %v", launches, err)
	}

}

// A person opens the ended session of a daemon run from the overview with
// Enter, on a Codex newer than the verified one: keys, window size and
// output pass both ways, and after the session ends the overview is back
// and takes the very next key, as often as they do it.
func TestTask78OverviewOpensANewerCodexSession(t *testing.T) {
	f, task, repo, _, stop := nativeFlowCLIFixture(t)
	defer stop(syscall.SIGTERM)
	codex := filepath.Join(f.root, "synthetic-providers", "codex")
	version := func(banner string) {
		t.Helper()
		sessionOK(t, os.WriteFile(codex+".version", []byte(banner+"\n"), 0600))
	}
	version("codex-cli 0.179.0")
	sessionOK(t, os.WriteFile(codex+".keys", nil, 0600))
	cmd := f.command(t)
	cmd.Dir = repo
	ordered, send, resize, wait := runOverviewTTYOrdered(t, cmd)
	expect := func(fragment string) {
		t.Helper()
		ordered(fragment)
	}
	expect("live · as of")
	expect(task.Title)
	send("\r")
	expect("Original report")
	send("\t\t\t\t\t")
	expect("Verified runs")
	review := func() {
		t.Helper()
		send("a")
		expect("Open native session")
		send("\r")
		expect("re-checks this subject")
	}
	for round, columns := range []uint16{101, 110} {
		review()
		send("\r")
		expect("Waiting for keys in 30 ")
		send("typed in the overview\n")
		expect("read <typed in the overview>")
		resize(29, columns)
		send("size\n")
		expect(fmt.Sprintf("size is 29 %d", columns))
		send("end\n")
		// The whole final output arrives before the overview returns.
		ordered("closing line 399", "Native session returned")
		status := successJSON[tracking.NativeStatus](t, f, "session", "status", "--project-id", string(task.ProjectID), string(task.ID))
		if status.Last == nil || status.Last.State != tracking.NativeExited || *status.Last.ExitCode != 0 {
			t.Fatalf("round %d did not end the session: %+v", round, status.Last)
		}
		resize(30, 120)
		expect("exited")
	}
	// The CLI's reason for the same error is what the overview shows.
	version("codex-cli 0.173.0")
	review()
	send("\r")
	expect("Codex 0.174.0 or later")
	open := f.call(t, "--json", "session", "status", "--project-id", string(task.ProjectID), string(task.ID))
	if open.code != 0 || strings.Contains(open.out, "launch_intended") {
		t.Fatalf("a refused CLI left an attempt: %+v", open)
	}
	sessionOK(t, os.Remove(codex))
	review()
	send("\r")
	expect("could not find")
	send("q")
	wait(0)
}

func TestOverviewRenameTaskCLI(t *testing.T) {
	f := newCLIFixture(t)
	stop := f.startDaemon(t, "daemon")
	defer stop(syscall.SIGTERM)
	owner := strings.Repeat("a", 64)
	scope := func(args ...string) []string { return append(args, "--project-id", owner) }
	successJSON[tracking.Project](t, f, scope("project", "create", "--name", "Rename Fixture")...)
	task := successJSON[tracking.Task](t, f, scope("task", "create", "--title", "Old card title", "--original-report", "Report body",
		"--priority", "2", "--label", "keep")...)
	get := func() tracking.Task {
		return successJSON[tracking.Task](t, f, scope("task", "get", "--task-id", string(task.ID))...)
	}
	cmd := f.command(t)
	expect, send, _, wait := runOverviewTTY(t, cmd)
	expect("Rename Fixture")
	send("\x1b[B\r")
	expect("Old card title")
	send("\r")
	expect("Report body")
	send("a")
	expect("Rename task")
	send("2")
	expect("> Old card title_")
	send("\x15New card title\r")
	expect("confirm")
	if got := get(); !reflect.DeepEqual(got, task) {
		t.Fatalf("reviewing a rename changed the task: %+v", got)
	}
	send("y")
	expect("Task renamed")
	renamed := get()
	if renamed.Title != "New card title" || renamed.Revision != 2 || renamed.Description != task.Description ||
		renamed.OriginalReport != task.OriginalReport || renamed.Priority != tracking.P2 ||
		!reflect.DeepEqual(renamed.Labels, []string{"keep"}) || renamed.Phase != task.Phase || renamed.Status != task.Status {
		t.Fatalf("rename changed more than the title: %+v", renamed)
	}
	send("a")
	expect("Rename task")
	send("2")
	expect("> New card title_")
	send(" again\r")
	expect("confirm")
	successJSON[tracking.Task](t, f, scope("task", "update", "--task-id", string(task.ID), "--revision", "2", "--title", "Other client title")...)
	send("y")
	expect("Review refreshed evidence and choose again.")
	if got := get(); got.Title != "Other client title" || got.Revision != 3 {
		t.Fatalf("stale rename modified the current task: %+v", got)
	}
	send("q")
	wait(0)
}
