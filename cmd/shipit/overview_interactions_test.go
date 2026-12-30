package main

import (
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
	// Inbox actions pre-fill the actor from $USER.
	cmd.Env = append(cmd.Env, "USER=fixture user")
	expect, send, _, wait := runOverviewTTY(t, cmd)
	expect("Interaction Fixture")
	send("\x1b[B\r")
	expect("Decision card")
	send("\r")
	expect("Original report")
	expect("Immutable original")
	send("\x1b")
	// The board is back with the card selected: its Keys row offers open.
	expect("open")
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
	// Enter on the pre-filled actor continues with it.
	expect("> fixture user_")
	send("\r")
	expect("confirm")
	send("y")
	expect("Decision recorded")
	read := get()
	if read.Read == nil || read.Read.Actor != "fixture user" || read.Resolution != nil || read.Revision != 2 {
		t.Fatalf("acknowledgement was not independent: %+v", read)
	}
	send("a")
	expect("Resolve · acknowledged")
	send("\r")
	expect("Actor (audit label)")
	// The field stays editable.
	expect("> fixture user_")
	send("\x15new resolver\r")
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
