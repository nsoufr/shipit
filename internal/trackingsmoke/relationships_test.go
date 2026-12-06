package trackingsmoke

import (
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
	"github.com/contribyard/shipit/internal/tracking"
)

func TestTaskRelationshipsSmoke(t *testing.T) {
	path := filepath.Join(t.TempDir(), "relationships.db")
	clock := func() time.Time { return time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC) }
	db, err := store.Open(path)
	check(t, err)
	t.Cleanup(func() { check(t, db.Close()) })
	var backend tracking.TrackingBackend = tracking.NewLocal(db, clock)
	owner := project.ID(strings.Repeat("a", 64))
	_, err = backend.CreateProject(owner, tracking.ProjectDraft{Name: "Synthetic project"})
	check(t, err)
	makeTask := func(title string) tracking.TaskID {
		t.Helper()
		task, err := backend.CreateTask(owner, tracking.NewTask{Title: title, OriginalReport: "Synthetic original report"})
		check(t, err)
		return task.ID
	}
	original := makeTask("Original parent")
	parent := makeTask("New parent")
	child := makeTask("Implementation child")
	prerequisite := makeTask("Independent prerequisite")
	check(t, backend.AttachTask(owner, child, original))
	check(t, backend.ReparentTask(owner, child, original, parent))
	check(t, backend.AddDependency(owner, child, prerequisite))
	check(t, backend.AddDependency(owner, child, prerequisite))
	if err := backend.AddDependency(owner, prerequisite, parent); !errors.Is(err, tracking.ErrCycle) {
		t.Fatalf("expected rejection of mixed completion cycle, got %v", err)
	}
	check(t, db.Close())

	db, err = store.Open(path)
	check(t, err)
	backend = tracking.NewLocal(db, clock)
	current, err := backend.GetTaskRelationships(owner, child)
	check(t, err)
	newParent, err := backend.GetTaskRelationships(owner, parent)
	check(t, err)
	previousParent, err := backend.GetTaskRelationships(owner, original)
	check(t, err)
	if current.ParentID != parent || !slices.Equal(current.DependencyIDs, []tracking.TaskID{prerequisite}) ||
		!slices.Equal(newParent.ChildIDs, []tracking.TaskID{child}) || len(previousParent.ChildIDs) != 0 {
		t.Fatalf("unexpected reopened relationships: child %+v, parent %+v, previous parent %+v", current, newParent, previousParent)
	}
	task, err := backend.GetTask(owner, child)
	check(t, err)
	if task.OriginalReport != "Synthetic original report" || task.Revision != 1 {
		t.Fatalf("relationship changes edited the task: %+v", task)
	}
	events, err := db.Events(5, 10)
	check(t, err)
	if len(events) != 3 {
		t.Fatalf("expected three committed relationship events, got %d", len(events))
	}
	check(t, backend.DetachTask(owner, child, parent))
	check(t, backend.RemoveDependency(owner, child, prerequisite))
	current, err = backend.GetTaskRelationships(owner, child)
	check(t, err)
	if current.ParentID != "" || len(current.DependencyIDs) != 0 {
		t.Fatalf("unexpected relationships after removal: %+v", current)
	}
	t.Log("parent changes and a dependency survived a bbolt restart. The mixed cycle and duplicate write added no events, and detach and remove cleared their links")
}
