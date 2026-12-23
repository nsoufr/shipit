package main

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/daemon"
	"github.com/contribyard/shipit/internal/tracking"
)

func TestCardCommandsCLI(t *testing.T) {
	f := newCLIFixture(t)
	stop := f.startDaemon(t, "daemon")
	owner := strings.Repeat("a", 64)
	successJSON[tracking.Project](t, f, "project", "create", "--project-id", owner, "--name", "Card commands")
	card := successJSON[tracking.Task](t, f, "task", "create", "--project-id", owner, "--title", "Review the card")
	type receipt struct {
		Task  tracking.Task
		Audit struct {
			Kind, Actor, Summary string
			PreviousPhase        tracking.Phase  `json:"previous_phase"`
			PreviousStatus       tracking.Status `json:"previous_status"`
			RunID                tracking.RunID  `json:"run_id"`
		}
	}
	call := func(action, revision string, args ...string) []string {
		return append([]string{"task", action, "--project-id", owner, "--task-id", string(card.ID),
			"--revision", revision, "--actor", "fixture"}, args...)
	}
	first := successJSON[receipt](t, f, call("report", "1", "--status", "waiting_for_user", "--summary", "Ready for review")...)
	if first.Task.Phase != tracking.PhaseBacklog || first.Task.Status != tracking.StatusWaitingForUser ||
		first.Audit.Kind != "task.reported" || first.Audit.Actor != "fixture" || first.Audit.Summary != "Ready for review" ||
		first.Audit.PreviousPhase != tracking.PhaseBacklog || first.Audit.PreviousStatus != tracking.StatusQueued {
		t.Fatalf("unexpected report: %+v", first)
	}
	second := successJSON[receipt](t, f, call("report", "2", "--status", "complete", "--summary", "Handing off",
		"--to-phase", "qa", "--to-status", "queued")...)
	if second.Task.Phase != tracking.PhaseQA || second.Task.Status != tracking.StatusQueued ||
		second.Task.PR != (tracking.PRRevision{}) || second.Task.Plan != (tracking.PlanVersion{}) {
		t.Fatalf("unexpected destination: %+v", second)
	}
	jsonError(t, f.call(t, append([]string{"--json"}, call("move", "3", "--phase", "missing", "--status", "complete")...)...), 4, "invalid_input")

	var wg sync.WaitGroup
	results := make(chan int, 2)
	for _, phase := range []string{"ship", "tad"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got := f.call(t, append([]string{"--json"}, call("move", "3", "--phase", phase, "--status", "complete")...)...)
			results <- got.code
		}()
	}
	wg.Wait()
	firstCode, secondCode := <-results, <-results
	if min(firstCode, secondCode) != 0 || max(firstCode, secondCode) != 6 {
		t.Fatalf("concurrent compare-and-swap exit codes: %d and %d", firstCode, secondCode)
	}
	if got := stop(syscall.SIGTERM); got.code != 0 {
		t.Fatalf("stop: %+v", got)
	}
}

func TestCardCommandsCLIArguments(t *testing.T) {
	f := newCLIFixture(t)
	for _, action := range []string{"move", "report"} {
		got := f.call(t, "task", action, "--help")
		if got.code != 0 || !strings.Contains(got.out, "task "+action) {
			t.Fatalf("help: %+v", got)
		}
	}
	id := strings.Repeat("b", 32)
	if _, err := (daemon.Client{}).MoveCard(t.Context(), "", tracking.TaskID(id), 1, tracking.CardUpdate{}); err != tracking.ErrInvalid {
		t.Fatalf("client accepted invalid scope: %v", err)
	}
	base := []string{"--json", "task", "move", "--phase", "qa", "--status", "queued", "--actor", "reviewer"}
	jsonError(t, f.call(t, append(append([]string{}, base...), "--task-id", id, "--revision", "0")...), 2, "invalid_arguments")
	jsonError(t, f.call(t, append(append([]string{}, base...), "--task-id", id, "--revision", "1", "--project-id", "invalid")...), 4, "invalid_input")
	jsonError(t, f.call(t, "--json", "task", "report", "--task-id", id, "--revision", "1", "--actor", "reviewer",
		"--status", "queued", "--summary", "test", "--to-status", "complete"), 2, "invalid_arguments")
	sessionOK(t, os.MkdirAll(f.config, 0700))
	badConfig := filepath.Join(f.config, "config.json")
	sessionOK(t, os.WriteFile(badConfig, []byte("{"), 0600))
	if got := f.call(t, append(base, "--task-id", id, "--revision", "1")...); got.code != 1 {
		t.Fatalf("invalid configuration: %+v", got)
	}
}

func TestCardCommandsCLIBoard(t *testing.T) {
	f := newCLIFixture(t)
	stop := f.startDaemon(t, "daemon")
	defer stop(syscall.SIGTERM)
	owner := strings.Repeat("a", 64)
	successJSON[tracking.Project](t, f, "project", "create", "--project-id", owner, "--name", "Move fixture")
	task := successJSON[tracking.Task](t, f, "task", "create", "--project-id", owner, "--title", "Move this fixture")
	expect, send, resize, wait := runOverviewTTY(t, f.command(t))
	resize(34, 120)
	expect("Move fixture")
	// at reads the task once the daemon has committed the given revision.
	at := func(revision uint64) tracking.Task {
		t.Helper()
		for deadline := time.Now().Add(8 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			got := successJSON[tracking.Task](t, f, "task", "get", "--project-id", owner, "--task-id", string(task.ID))
			if got.Revision == revision || time.Now().After(deadline) {
				return got
			}
		}
	}
	// g opens the picker on the card's own position, where Enter moves
	// nothing. Five phases to the right is TAD, and 4 is Blocked.
	send("\x1b[B\r")
	expect(task.Title)
	send("g")
	expect("pick another phase or status")
	send("\r")
	send("\x1b[C\x1b[C\x1b[C\x1b[C\x1b[C4")
	send("nMoved from the terminal\r")
	expect("Moved to TAD · Blocked")
	got := at(2)
	if got.Phase != tracking.PhaseTAD || got.Status != tracking.StatusBlocked || got.Revision != 2 {
		t.Fatalf("board did not commit exact move: %+v", got)
	}
	// u, as the next key, moves the card back at the revision the move
	// returned.
	send("u")
	expect("Backlog · Queued")
	if got = at(3); got.Phase != tracking.PhaseBacklog || got.Status != tracking.StatusQueued || got.Revision != 3 {
		t.Fatalf("undo did not move the card back: %+v", got)
	}
	// The open task has the same picker in its box. A card another client
	// moved since it was displayed is left alone.
	send("\r")
	expect("Move card")
	send("g")
	expect("┌─")
	send("\x1b[C\x1b[C\x1b[C\x1b[C\x1b[C4")
	human := f.call(t, "task", "move", "--project-id", owner, "--task-id", string(task.ID), "--revision", "3",
		"--phase", "ship", "--status", "complete", "--actor", "operator")
	if human.code != 0 || !strings.Contains(human.out, task.Title) {
		t.Fatalf("human move: %+v", human)
	}
	send("\r")
	expect("Subject changed or was removed")
	if got = at(4); got.Phase != tracking.PhaseShip || got.Status != tracking.StatusComplete || got.Revision != 4 {
		t.Fatalf("a stale move changed the card: %+v", got)
	}
	send("q")
	wait(0)
}
