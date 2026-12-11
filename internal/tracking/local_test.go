package tracking

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
)

var fixtureTime = time.Date(2026, time.January, 2, 3, 4, 5, 6, time.UTC)

func projectID(n int) project.ID { return project.ID(fmt.Sprintf("%064x", n)) }

func taskID(n int) TaskID { return TaskID(fmt.Sprintf("%032x", n)) }

func openFixture(t *testing.T, path string) *store.Store {
	t.Helper()
	db, err := store.Open(path)
	require(t, err)
	t.Cleanup(func() { require(t, db.Close()) })
	return db
}

func require(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func assertError(t *testing.T, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("got error %v, want %v", err, want)
	}
}

func assertEqual[T any](t *testing.T, got, want T) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v, want %#v", got, want)
	}
}

func backendFixture(t *testing.T) (*Local, *store.Store) {
	t.Helper()
	db := openFixture(t, filepath.Join(t.TempDir(), "tracking.db"))
	return NewLocal(db, func() time.Time { return fixtureTime }), db
}

func createProject(t *testing.T, local TrackingBackend, id project.ID) Project {
	t.Helper()
	created, err := local.CreateProject(id, ProjectDraft{Name: "Example project"})
	require(t, err)
	return created
}

func createTask(t *testing.T, local TrackingBackend, id project.ID) Task {
	t.Helper()
	created, err := local.CreateTask(id, NewTask{Title: "Example task", OriginalReport: "Original report"})
	require(t, err)
	return created
}

func TestTrackingRecordsAndAuditSurviveReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tracking.db")
	db := openFixture(t, path)
	localTime := fixtureTime.In(time.FixedZone("fixture", -3*60*60))
	local := NewLocal(db, func() time.Time { return localTime })
	id := projectID(1)
	created := createProject(t, local, id)
	assertEqual(t, created, Project{ID: id, Name: "Example project", Revision: 1, CreatedAt: fixtureTime, UpdatedAt: fixtureTime})

	labels := []string{"Frontend", "needs reproduction"}
	task, err := local.CreateTask(id, NewTask{Title: "Example task", OriginalReport: "Observed output\nExpected output\n", Labels: labels})
	require(t, err)
	if !validID(string(task.ID)) {
		t.Fatalf("invalid task ID %q", task.ID)
	}
	taskIdentifier := task.ID
	labels[0] = "caller edit"
	assertEqual(t, task, Task{
		ID: taskIdentifier, ProjectID: id, Title: "Example task", OriginalReport: "Observed output\nExpected output\n",
		Description: "Observed output\nExpected output\n", Priority: P4, Labels: []string{"Frontend", "needs reproduction"},
		Revision: 1, CreatedAt: fixtureTime, UpdatedAt: fixtureTime, Phase: PhaseBacklog, Status: StatusQueued,
	})
	task.Labels[0] = "another caller edit"
	loadedTask, err := local.GetTask(id, taskIdentifier)
	require(t, err)
	assertEqual(t, loadedTask.Labels, []string{"Frontend", "needs reproduction"})

	localTime = localTime.Add(time.Minute)
	updatedAt := fixtureTime.Add(time.Minute)
	finalProject, err := local.UpdateProject(id, created.Revision, ProjectDraft{Name: "New project name", Description: "New overview"})
	require(t, err)
	assertEqual(t, finalProject, Project{ID: id, Name: "New project name", Description: "New overview", Revision: 2, CreatedAt: fixtureTime, UpdatedAt: updatedAt})
	finalTask, err := local.UpdateTask(id, taskIdentifier, task.Revision, TaskDraft{
		Title: "New task title", Description: "Refined description", Priority: P1, Labels: []string{"reviewed"},
	})
	require(t, err)
	assertEqual(t, finalTask, Task{
		ID: taskIdentifier, ProjectID: id, Title: "New task title", OriginalReport: "Observed output\nExpected output\n",
		Description: "Refined description", Priority: P1, Labels: []string{"reviewed"}, Revision: 2,
		CreatedAt: fixtureTime, UpdatedAt: updatedAt, Phase: PhaseBacklog, Status: StatusQueued,
	})
	require(t, db.Close())

	db = openFixture(t, path)
	local = NewLocal(db, nil)
	gotProject, err := local.GetProject(id)
	require(t, err)
	assertEqual(t, gotProject, finalProject)
	gotTask, err := local.GetTask(id, taskIdentifier)
	require(t, err)
	assertEqual(t, gotTask, finalTask)
	events, err := db.Events(0, 10)
	require(t, err)
	wantEvents := []AuditEvent{
		{Kind: "project.created", ProjectID: id, Revision: 1, At: fixtureTime},
		{Kind: "task.created", ProjectID: id, TaskID: taskIdentifier, Revision: 1, At: fixtureTime, Phase: PhaseBacklog, Status: StatusQueued},
		{Kind: "project.updated", ProjectID: id, Revision: 2, At: updatedAt},
		{Kind: "task.updated", ProjectID: id, TaskID: taskIdentifier, Revision: 2, At: updatedAt},
	}
	assertEqual(t, len(events), len(wantEvents))
	for i, event := range events {
		assertEqual(t, event.ID, uint64(i+1))
		assertEqual(t, event.Namespace, auditNamespace)
		var audit AuditEvent
		require(t, json.Unmarshal(event.Data, &audit))
		assertEqual(t, audit, wantEvents[i])
		if strings.Contains(string(event.Data), "Observed output") {
			t.Fatal("audit metadata duplicates the report text")
		}
	}
}

func TestTrackingRejectsInvalidAndCrossProjectOperations(t *testing.T) {
	local, db := backendFixture(t)
	first, second, absent := projectID(1), projectID(2), projectID(3)
	createProject(t, local, first)
	createProject(t, local, second)
	task := createTask(t, local, first)

	_, err := local.CreateProject(first, ProjectDraft{Name: "Duplicate"})
	assertError(t, err, ErrConflict)
	_, err = local.CreateProject("random", ProjectDraft{Name: "Invalid ID"})
	assertError(t, err, ErrInvalid)
	_, err = local.CreateProject(absent, ProjectDraft{Name: " \t"})
	assertError(t, err, ErrInvalid)
	_, err = local.CreateProject(absent, ProjectDraft{Name: "valid", Description: "\xff"})
	assertError(t, err, ErrInvalid)
	_, err = local.GetProject("random")
	assertError(t, err, ErrInvalid)
	_, err = local.GetProject(absent)
	assertError(t, err, ErrNotFound)
	_, err = local.GetTask("random", task.ID)
	assertError(t, err, ErrInvalid)
	_, err = local.GetTask(first, "not-an-id")
	assertError(t, err, ErrInvalid)
	_, err = local.GetTask(second, task.ID)
	assertError(t, err, ErrNotFound)
	_, err = local.CreateTask(absent, NewTask{Title: "Orphan"})
	assertError(t, err, ErrNotFound)
	_, err = local.UpdateTask(second, task.ID, 1, TaskDraft{Title: "Wrong project"})
	assertError(t, err, ErrNotFound)
	_, err = local.UpdateTask(first, task.ID, 0, TaskDraft{Title: "Expected revision required"})
	assertError(t, err, ErrInvalid)
	_, err = local.UpdateTask(first, task.ID, 2, TaskDraft{Title: "Future revision"})
	assertError(t, err, ErrConflict)
	_, err = local.UpdateTask(first, task.ID, 1, TaskDraft{Title: "\n"})
	assertError(t, err, ErrInvalid)
	_, err = local.UpdateTask(first, task.ID, 1, TaskDraft{Title: "Valid", Description: "\xff"})
	assertError(t, err, ErrInvalid)
	_, err = local.UpdateProject(first, 9, ProjectDraft{Name: "Future revision"})
	assertError(t, err, ErrConflict)
	_, err = local.UpdateProject(first, 0, ProjectDraft{Name: "Expected revision required"})
	assertError(t, err, ErrInvalid)
	_, err = local.UpdateProject(first, 1, ProjectDraft{Name: " "})
	assertError(t, err, ErrInvalid)
	_, err = local.UpdateProject(absent, 1, ProjectDraft{Name: "Missing project"})
	assertError(t, err, ErrNotFound)
	_, err = local.ListTasks(absent, PageRequest{})
	assertError(t, err, ErrNotFound)

	for _, input := range []NewTask{
		{Title: "Valid", Priority: 5},
		{Title: "Valid", Labels: []string{"foo", "foo"}},
		{Title: "Valid", Labels: []string{""}},
		{Title: "Valid", Labels: []string{" foo"}},
		{Title: "Valid", Labels: []string{"\xff"}},
		{Title: "\xff"},
		{Title: "Valid", OriginalReport: "\xff"},
	} {
		_, err := local.CreateTask(first, input)
		assertError(t, err, ErrInvalid)
	}
	events, err := db.Events(0, 20)
	require(t, err)
	assertEqual(t, len(events), 3)
	got, err := local.GetTask(first, task.ID)
	require(t, err)
	assertEqual(t, got, task)
}

func TestTrackingListsStableBoundedProjectScopedPages(t *testing.T) {
	local, _ := backendFixture(t)
	first, second, third := projectID(1), projectID(2), projectID(3)
	empty, err := local.ListProjects(PageRequest{})
	require(t, err)
	assertEqual(t, empty, Page[Project]{Items: []Project{}})
	for _, id := range []project.ID{third, first, second} {
		createProject(t, local, id)
	}
	projects, err := local.ListProjects(PageRequest{Limit: 1})
	require(t, err)
	assertEqual(t, len(projects.Items), 1)
	assertEqual(t, projects.Items[0].ID, first)
	if projects.NextCursor == "" {
		t.Fatal("missing project continuation")
	}
	lastProjects, err := local.ListProjects(PageRequest{Cursor: projects.NextCursor, Limit: 2})
	require(t, err)
	assertEqual(t, len(lastProjects.Items), 2)
	assertEqual(t, []project.ID{lastProjects.Items[0].ID, lastProjects.Items[1].ID}, []project.ID{second, third})
	assertEqual(t, lastProjects.NextCursor, "")

	var ids []TaskID
	for range 5 {
		ids = append(ids, createTask(t, local, first).ID)
	}
	slices.Sort(ids)
	other := createTask(t, local, second)
	one, err := local.ListTasks(first, PageRequest{Limit: 2})
	require(t, err)
	assertEqual(t, idsOf(one.Items), ids[:2])
	next, err := local.ListTasks(first, PageRequest{Limit: 2, Cursor: one.NextCursor})
	require(t, err)
	assertEqual(t, idsOf(next.Items), ids[2:4])
	last, err := local.ListTasks(first, PageRequest{Limit: 2, Cursor: next.NextCursor})
	require(t, err)
	assertEqual(t, idsOf(last.Items), ids[4:])
	assertEqual(t, last.NextCursor, "")
	emptyTasks, err := local.ListTasks(third, PageRequest{Limit: 1})
	require(t, err)
	assertEqual(t, emptyTasks, Page[Task]{Items: []Task{}})
	otherTasks, err := local.ListTasks(second, PageRequest{})
	require(t, err)
	assertEqual(t, otherTasks, Page[Task]{Items: []Task{other}})

	for _, request := range []PageRequest{{Limit: -1}, {Limit: MaxPageSize + 1}, {Cursor: "garbage"}, {Cursor: one.NextCursor}} {
		_, err := local.ListProjects(request)
		assertError(t, err, ErrInvalid)
	}
	for _, cursor := range []string{one.NextCursor, projects.NextCursor, taskNamespace(second) + ":not-a-task"} {
		_, err := local.ListTasks(second, PageRequest{Cursor: cursor})
		assertError(t, err, ErrInvalid)
	}
	_, err = local.ListTasks("invalid", PageRequest{})
	assertError(t, err, ErrInvalid)
}

func TestTrackingPageSizeBoundaries(t *testing.T) {
	local, _ := backendFixture(t)
	owner := projectID(1)
	createProject(t, local, owner)
	var ids []TaskID
	for range MaxPageSize + 1 {
		ids = append(ids, createTask(t, local, owner).ID)
	}
	slices.Sort(ids)
	first, err := local.ListTasks(owner, PageRequest{})
	require(t, err)
	assertEqual(t, idsOf(first.Items), ids[:DefaultPageSize])
	next, err := local.ListTasks(owner, PageRequest{Cursor: first.NextCursor, Limit: MaxPageSize})
	require(t, err)
	assertEqual(t, idsOf(next.Items), ids[DefaultPageSize:])
	assertEqual(t, next.NextCursor, "")
	wide, err := local.ListTasks(owner, PageRequest{Limit: MaxPageSize})
	require(t, err)
	assertEqual(t, idsOf(wide.Items), ids[:MaxPageSize])
	tail, err := local.ListTasks(owner, PageRequest{Cursor: wide.NextCursor, Limit: 1})
	require(t, err)
	assertEqual(t, idsOf(tail.Items), ids[MaxPageSize:])
	assertEqual(t, tail.NextCursor, "")
}

func idsOf(tasks []Task) []TaskID {
	result := make([]TaskID, 0, len(tasks))
	for _, task := range tasks {
		result = append(result, task.ID)
	}
	return result
}

func TestConcurrentUpdatesFromSameRevisionCommitOnlyOnce(t *testing.T) {
	local, db := backendFixture(t)
	id := projectID(1)
	project := createProject(t, local, id)
	task := createTask(t, local, id)

	for _, tc := range []struct {
		name   string
		update func(*Local, string) error
	}{
		{"project", func(b *Local, title string) error {
			_, err := b.UpdateProject(id, project.Revision, ProjectDraft{Name: title})
			return err
		}},
		{"task", func(b *Local, title string) error {
			_, err := b.UpdateTask(id, task.ID, task.Revision, TaskDraft{Title: title})
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			started := make(chan struct{}, 2)
			release := make(chan struct{})
			clock := func() time.Time {
				started <- struct{}{}
				<-release
				return fixtureTime.Add(-time.Hour)
			}
			results := make(chan error, 2)
			var wait sync.WaitGroup
			for _, title := range []string{"Candidate 1", "Candidate 2"} {
				wait.Go(func() { results <- tc.update(NewLocal(db, clock), title) })
			}
			timer := time.NewTimer(5 * time.Second)
			defer timer.Stop()
			for range 2 {
				select {
				case <-started:
				case <-timer.C:
					close(release)
					wait.Wait()
					t.Fatal("updates did not reach the clock after reading the same revision")
				}
			}
			close(release)
			wait.Wait()
			close(results)
			var committed, conflicts int
			for err := range results {
				switch {
				case err == nil:
					committed++
				case errors.Is(err, ErrConflict):
					conflicts++
				default:
					t.Errorf("unexpected update error: %v", err)
				}
			}
			assertEqual(t, committed, 1)
			assertEqual(t, conflicts, 1)
		})
	}
	gotProject, err := local.GetProject(id)
	require(t, err)
	assertEqual(t, gotProject.Revision, uint64(2))
	assertEqual(t, gotProject.UpdatedAt, fixtureTime)
	gotTask, err := local.GetTask(id, task.ID)
	require(t, err)
	assertEqual(t, gotTask.Revision, uint64(2))
	assertEqual(t, gotTask.UpdatedAt, fixtureTime)
	events, err := db.Events(0, 20)
	require(t, err)
	assertEqual(t, len(events), 4)
	assertEqual(t, events[2].ID, uint64(3))
	assertEqual(t, events[3].ID, uint64(4))
}

func TestTrackingStorageFailuresAndCorruptRows(t *testing.T) {
	local, db := backendFixture(t)
	id := projectID(1)
	createProject(t, local, id)
	task := createTask(t, local, id)
	invalidClock := NewLocal(db, func() time.Time {
		return time.Date(10000, time.January, 1, 0, 0, 0, 0, time.UTC)
	})
	_, err := invalidClock.CreateProject(projectID(2), ProjectDraft{Name: "Invalid timestamp"})
	assertError(t, err, ErrInvalid)
	_, err = local.GetProject(projectID(2))
	assertError(t, err, ErrNotFound)
	events, err := db.Events(0, 20)
	require(t, err)
	assertEqual(t, len(events), 2)

	require(t, db.Write([]store.Change{
		{Namespace: taskNamespace(id), Key: string(task.ID), Value: []byte("invalid json")},
	}, []store.NewEvent{{Namespace: "fixture"}}))
	_, err = local.GetTask(id, task.ID)
	assertError(t, err, store.ErrCorrupt)
	_, err = local.ListTasks(id, PageRequest{})
	assertError(t, err, store.ErrCorrupt)

	require(t, db.Write([]store.Change{
		{Namespace: projectNamespace, Key: string(id), Value: []byte("{}")},
	}, []store.NewEvent{{Namespace: "fixture"}}))
	_, err = local.GetProject(id)
	assertError(t, err, store.ErrCorrupt)
	_, err = local.ListProjects(PageRequest{})
	assertError(t, err, store.ErrCorrupt)
	_, err = local.CreateTask(id, NewTask{Title: "Corrupt parent"})
	assertError(t, err, store.ErrCorrupt)
	require(t, db.Close())

	_, err = local.GetTask(id, task.ID)
	assertError(t, err, store.ErrClosed)
	_, err = local.CreateProject(projectID(2), ProjectDraft{Name: "Closed store"})
	assertError(t, err, store.ErrClosed)
	_, err = local.ListProjects(PageRequest{})
	assertError(t, err, store.ErrClosed)
}

func TestTaskListRejectsMissingSplitPublication(t *testing.T) {
	local, db := backendFixture(t)
	owner := projectID(1)
	createProject(t, local, owner)
	parent := createTask(t, local, owner)
	input := SplitInput{
		ChildID:     taskID(42),
		Scope:       "Synthetic split report",
		SplitOrigin: SplitOrigin{ParentID: parent.ID, ParentRevision: parent.Revision, Title: "Child", Actor: "fixture"},
	}
	receipt, err := local.SplitTask(owner, input)
	require(t, err)
	namespace := splitNamespace(owner)
	raw, err := db.Get(namespace, string(receipt.Task.ID))
	require(t, err)
	replaceEligibilityRow(t, db, namespace, string(receipt.Task.ID), nil)
	before := inboxEvents(t, db)
	_, err = local.ListTasks(owner, PageRequest{})
	assertError(t, err, store.ErrCorrupt)
	assertEqual(t, inboxEvents(t, db), before)
	replaceEligibilityRow(t, db, namespace, string(receipt.Task.ID), raw)
	listed, err := local.ListTasks(owner, PageRequest{})
	require(t, err)
	assertEqual(t, len(listed.Items), 2)
	for _, item := range listed.Items {
		if item.ID == receipt.Task.ID {
			assertEqual(t, item, receipt.Task)
			return
		}
	}
	t.Fatal("task list omitted the restored split")
}
