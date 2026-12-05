package trackingsmoke

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
	"github.com/contribyard/shipit/internal/tracking"
)

func TestLocalTrackingSmoke(t *testing.T) {
	path := filepath.Join(t.TempDir(), "local.db")
	open := func() *store.Store {
		t.Helper()
		db, err := store.Open(path)
		check(t, err)
		t.Cleanup(func() { check(t, db.Close()) })
		return db
	}
	db := open()
	instant := time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC)
	clock := func() time.Time { return instant }
	var backend tracking.TrackingBackend = tracking.NewLocal(db, clock)
	owner := project.ID(strings.Repeat("a", 64))
	other := project.ID(strings.Repeat("b", 64))
	p, err := backend.CreateProject(owner, tracking.ProjectDraft{Name: "Synthetic project"})
	check(t, err)
	_, err = backend.CreateProject(other, tracking.ProjectDraft{Name: "Second synthetic project"})
	check(t, err)
	projects, err := backend.ListProjects(tracking.PageRequest{Limit: 1})
	check(t, err)
	if !reflect.DeepEqual(projects.Items, []tracking.Project{p}) || projects.NextCursor == "" {
		t.Fatalf("first project page = %+v", projects)
	}
	projectEnd, err := backend.ListProjects(tracking.PageRequest{Cursor: projects.NextCursor})
	check(t, err)
	if len(projectEnd.Items) != 1 || projectEnd.Items[0].ID != other || projectEnd.NextCursor != "" {
		t.Fatalf("second project page = %+v", projectEnd)
	}
	first, err := backend.CreateTask(owner, tracking.NewTask{Title: "Synthetic incident", OriginalReport: "Synthetic original observations"})
	check(t, err)
	second, err := backend.CreateTask(owner, tracking.NewTask{Title: "Second incident"})
	check(t, err)
	outside, err := backend.CreateTask(other, tracking.NewTask{Title: "Different project's incident"})
	check(t, err)
	if first.Priority != tracking.P4 || first.OriginalReport != first.Description || first.Revision != 1 {
		t.Fatalf("unexpected defaults or missing original report: %+v", first)
	}
	if _, err := backend.GetTask(other, first.ID); !errors.Is(err, tracking.ErrNotFound) {
		t.Fatalf("cross-project task lookup returned %v", err)
	}
	instant = instant.Add(time.Minute)
	updatedProject, err := backend.UpdateProject(owner, p.Revision, tracking.ProjectDraft{Name: "Renamed synthetic project"})
	check(t, err)
	update := tracking.TaskDraft{Title: "Clarified incident", Description: "Synthetic revised observations", Priority: tracking.P1, Labels: []string{"synthetic"}}
	updatedTask, err := backend.UpdateTask(owner, first.ID, first.Revision, update)
	check(t, err)
	if updatedTask.ID != first.ID || updatedTask.OriginalReport != first.OriginalReport || updatedTask.Description != update.Description ||
		updatedTask.Priority != tracking.P1 || !reflect.DeepEqual(updatedTask.Labels, update.Labels) ||
		!updatedTask.UpdatedAt.Equal(instant) || !updatedTask.CreatedAt.Equal(first.CreatedAt) {
		t.Fatalf("unexpected task after update: %+v", updatedTask)
	}
	if _, err := backend.UpdateTask(owner, first.ID, first.Revision, tracking.TaskDraft{Title: "Stale overwrite"}); !errors.Is(err, tracking.ErrConflict) {
		t.Fatalf("stale update returned %v", err)
	}
	check(t, db.Close())

	db = open()
	backend = tracking.NewLocal(db, clock)
	persistedProject, err := backend.GetProject(owner)
	check(t, err)
	persistedTask, err := backend.GetTask(owner, first.ID)
	check(t, err)
	if !reflect.DeepEqual(persistedProject, updatedProject) || !reflect.DeepEqual(persistedTask, updatedTask) {
		t.Fatal("project or task changed after reopening the database")
	}
	page, err := backend.ListTasks(owner, tracking.PageRequest{Limit: 1})
	check(t, err)
	if len(page.Items) != 1 || page.NextCursor == "" {
		t.Fatalf("first task page = %+v", page)
	}
	last, err := backend.ListTasks(owner, tracking.PageRequest{Cursor: page.NextCursor, Limit: 1})
	check(t, err)
	if len(last.Items) != 1 || last.NextCursor != "" {
		t.Fatalf("last task page = %+v", last)
	}
	expected := []tracking.Task{updatedTask, second}
	if expected[0].ID > expected[1].ID {
		expected[0], expected[1] = expected[1], expected[0]
	}
	if !reflect.DeepEqual([]tracking.Task{page.Items[0], last.Items[0]}, expected) {
		t.Fatal("task pages did not return own tasks in ascending ID order")
	}
	otherTasks, err := backend.ListTasks(other, tracking.PageRequest{})
	check(t, err)
	if !reflect.DeepEqual(otherTasks.Items, []tracking.Task{outside}) {
		t.Fatal("list returned tasks from another project")
	}

	events, err := db.Events(0, 10)
	check(t, err)
	if len(events) != 7 {
		t.Fatalf("expected 7 events for committed mutations, got %d", len(events))
	}
	var audit tracking.AuditEvent
	check(t, json.Unmarshal(events[6].Data, &audit))
	if events[6].ID != 7 || events[6].Namespace != "tracking" ||
		audit.Kind != "task.updated" || audit.ProjectID != owner || audit.TaskID != first.ID || audit.Revision != updatedTask.Revision || !audit.At.Equal(instant) {
		t.Fatalf("unexpected task update audit event: %+v", audit)
	}
	t.Log("local tracking created, read, updated and paginated projects and project-scoped tasks in bbolt, preserved intake text across restart, and committed just the successful mutations to the audit log")
}

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
