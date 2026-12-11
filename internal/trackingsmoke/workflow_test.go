package trackingsmoke

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/flow"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
	"github.com/contribyard/shipit/internal/tracking"
)

func TestTaskWorkflowSmoke(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "workflow.db")
	clock := func() time.Time { return time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC) }
	db, err := store.Open(path)
	check(t, err)
	t.Cleanup(func() { check(t, db.Close()) })
	local := tracking.NewLocal(db, clock)
	owner := project.ID(strings.Repeat("a", 64))
	_, err = local.CreateProject(owner, tracking.ProjectDraft{Name: "Synthetic repository"})
	check(t, err)
	task, err := local.CreateTask(owner, tracking.NewTask{Title: "Fix regression", OriginalReport: "Synthetic observations"})
	check(t, err)
	if task.Phase != tracking.PhaseBacklog || task.Status != tracking.StatusQueued {
		t.Fatalf("new task has unexpected workflow: %+v", task)
	}

	// Simulate a database upgraded after an operator stopped the card.
	decision := tracking.HumanDecision{ProjectID: owner, TaskID: task.ID, Version: 1, ReviewedRevision: task.Revision,
		Action: tracking.Stop, Actor: "previous operator", RecordedAt: clock()}
	task.Revision, task.DecisionVersion, task.Status, task.Stopped = 2, 1, tracking.StatusBlocked, true
	taskRow, err := json.Marshal(task)
	check(t, err)
	decisionRow, err := json.Marshal(decision)
	check(t, err)
	check(t, db.Write([]store.Change{
		{Namespace: "tracking.tasks." + string(owner), Key: string(task.ID), Value: taskRow},
		{Namespace: "tracking.decisions." + string(owner) + "." + string(task.ID), Key: "0000000000000001", Value: decisionRow},
	}, []store.NewEvent{{Namespace: "fixture"}}))
	check(t, db.Close())

	db, err = store.Open(path)
	check(t, err)
	local = tracking.NewLocal(db, clock)
	view := tracking.FlowView{ProjectID: owner, Definition: flow.Default()}
	change := tracking.CardUpdate{Actor: "operator", Phase: tracking.PhaseQA, Status: tracking.StatusQueued}
	_, err = local.UpdateCard(view, task.ID, task.Revision-1, change, false)
	if !errors.Is(err, tracking.ErrConflict) {
		t.Fatalf("stale card revision should conflict after reopen, got %v", err)
	}
	moved, err := local.UpdateCard(view, task.ID, task.Revision, change, false)
	check(t, err)
	if moved.Task.Phase != change.Phase || moved.Task.Status != change.Status || moved.Task.Stopped ||
		moved.Audit.PreviousPhase != tracking.PhaseBacklog || moved.Audit.PreviousStatus != tracking.StatusBlocked ||
		moved.Audit.Actor != change.Actor {
		t.Fatalf("move did not audit and apply the requested position: %+v", moved)
	}
	page, err := local.ListTaskDecisions(owner, task.ID, tracking.PageRequest{})
	check(t, err)
	reopened, err := local.GetTask(owner, task.ID)
	check(t, err)
	if len(page.Items) != 1 || page.Items[0] != decision || reopened.OriginalReport != "Synthetic observations" ||
		reopened.Revision != moved.Task.Revision || reopened.DecisionVersion != task.DecisionVersion {
		t.Fatalf("history or original report changed: task %+v, page %+v", reopened, page)
	}
	t.Log("moved a stopped legacy card after reopen and preserved its immutable decision and original report")
}
