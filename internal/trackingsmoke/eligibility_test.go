package trackingsmoke

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
	"github.com/contribyard/shipit/internal/tracking"
)

func TestExecutionEligibilitySmoke(t *testing.T) {
	path := filepath.Join(t.TempDir(), "eligibility.db")
	clock := func() time.Time { return time.Date(2026, 7, 4, 12, 34, 56, 987, time.UTC) }
	db, err := store.Open(path)
	check(t, err)
	t.Cleanup(func() { check(t, db.Close()) })
	local := tracking.NewLocal(db, clock)
	owner := project.ID(strings.Repeat("b", 64))
	_, err = local.CreateProject(owner, tracking.ProjectDraft{Name: "Synthetic repository"})
	check(t, err)
	subject, err := local.CreateTask(owner, tracking.NewTask{Title: "Investigate a queued task"})
	check(t, err)
	prerequisite, err := local.CreateTask(owner, tracking.NewTask{Title: "Deliver the prerequisite"})
	check(t, err)
	check(t, local.AddDependency(owner, subject.ID, prerequisite.ID))
	view := establishAutopilot(t, local, owner, 1)
	_, err = local.EnableProjectExecution(owner, 0, "operator")
	check(t, err)
	move := tracking.CardUpdate{Actor: "fixture", Phase: tracking.PhaseShip, Status: tracking.StatusWaitingForUser}
	pending, err := local.UpdateCard(view, prerequisite.ID, prerequisite.Revision, move, false)
	check(t, err)
	check(t, db.Close())
	db, err = store.Open(path)
	check(t, err)
	noClock := tracking.NewLocal(db, func() time.Time {
		t.Error("eligibility read the clock")
		return time.Time{}
	})
	before, err := db.Events(0, 20)
	check(t, err)
	claim, selected, err := noClock.SelectAutopilot(view, "backlog")
	check(t, err)
	if claim.ID != "" || selected.ID != "" {
		t.Fatalf("admitted a task whose prerequisite is waiting in the done phase: %+v and %+v", claim, selected)
	}
	after, err := db.Events(0, 20)
	check(t, err)
	if len(before) != 7 || len(after) != len(before) || after[len(after)-1].ID != before[len(before)-1].ID {
		t.Fatalf("inspection changed the persistent event log: before=%d after=%d", len(before), len(after))
	}
	local = tracking.NewLocal(db, clock)
	move.Status = tracking.StatusComplete
	_, err = local.UpdateCard(view, prerequisite.ID, pending.Task.Revision, move, false)
	check(t, err)
	claim, selected, err = local.SelectAutopilot(view, "backlog")
	check(t, err)
	if claim.TaskID != subject.ID || selected.ID != subject.ID || selected.Revision != subject.Revision {
		t.Fatalf("audited completion in the done phase did not make the waiting card eligible: %+v and %+v", claim, selected)
	}
	t.Log("reopened local dependencies in bbolt and admitted the subject only after its prerequisite completed the done phase")
}
