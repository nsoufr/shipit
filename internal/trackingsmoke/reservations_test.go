package trackingsmoke

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
	"github.com/contribyard/shipit/internal/tracking"
)

func TestExecutionReservationSmoke(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "reservations.db")
	cfg, err := config.Load(filepath.Join(dir, "absent-config.json"))
	check(t, err)
	clock := func() time.Time { return time.Date(2026, 7, 4, 12, 34, 56, 987, time.UTC) }
	open := func() (*store.Store, *tracking.Local, *tracking.Reservations) {
		db, err := store.Open(path)
		check(t, err)
		t.Cleanup(func() { check(t, db.Close()) })
		local := tracking.NewLocal(db, clock)
		return db, local, local.Reservations(cfg)
	}
	db, local, ledger := open()
	owner := project.ID(strings.Repeat("b", 64))
	_, err = local.CreateProject(owner, tracking.ProjectDraft{Name: "Synthetic repository"})
	check(t, err)
	subject, err := local.CreateTask(owner, tracking.NewTask{Title: "Reserve one task slot"})
	check(t, err)
	view := establishAutopilot(t, local, owner, 1)
	claim, selected, err := local.SelectAutopilot(view, "backlog")
	check(t, err)
	if claim.ID != "" || selected.ID != "" {
		t.Fatalf("default pause must block admission, got %+v and %+v", claim, selected)
	}
	_, err = local.EnableProjectExecution(owner, 0, "operator")
	check(t, err)
	claim, selected, err = local.SelectAutopilot(view, "backlog")
	check(t, err)
	if selected.ID != subject.ID {
		t.Fatalf("reserved the wrong card: %+v", selected)
	}
	if claim.ID == "" || claim.TaskRevision != subject.Revision || claim.ReservedAt != clock() {
		t.Fatalf("reservation metadata is incomplete: %+v", claim)
	}
	check(t, db.Close())
	db, local, ledger = open()
	current, err := ledger.ActiveForTask(owner, subject.ID)
	check(t, err)
	if current != claim {
		t.Fatalf("reservation changed on reopen: %+v", current)
	}
	_, err = local.PauseProjectExecution(owner, 1, "maintenance")
	check(t, err)
	released, err := ledger.Release(owner, claim.ID, claim.Revision, "operator")
	check(t, err)
	check(t, db.Close())
	db, local, ledger = open()
	history, err := ledger.List(owner, tracking.PageRequest{Limit: 1})
	check(t, err)
	if len(history.Items) != 1 || history.Items[0] != released || released.Revision != 2 || released.ReleasedBy != "operator" {
		t.Fatalf("terminal history did not survive reopen: %+v", history)
	}
	_, err = ledger.ActiveForTask(owner, subject.ID)
	if !errors.Is(err, tracking.ErrNotFound) {
		t.Fatalf("released task still occupies a slot: %v", err)
	}
	currentTask, err := local.GetTask(owner, subject.ID)
	check(t, err)
	if currentTask.Revision != subject.Revision || currentTask.Phase != subject.Phase || currentTask.Status != subject.Status {
		t.Fatalf("reservation changed task workflow: %+v", currentTask)
	}
	events, err := db.Events(0, 20)
	check(t, err)
	if len(events) != 7 || events[4].Namespace != "execution.reservations" || events[6].Namespace != events[4].Namespace {
		t.Fatalf("unexpected control or reservation history: %+v", events)
	}
	t.Log("reopened active and released reservations with bbolt, preserved audit and task state, and released capacity while paused")
}
