package overview

import (
	"context"
	"reflect"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/tracking"
)

type renameFixture struct {
	*interactionFixture
	renames   []renameWrite
	renameErr error
}

type renameWrite struct {
	owner    project.ID
	task     tracking.TaskID
	revision uint64
	draft    tracking.TaskDraft
}

func (f *renameFixture) UpdateTask(_ context.Context, owner project.ID, id tracking.TaskID, revision uint64, draft tracking.TaskDraft) (tracking.Task, error) {
	f.renames = append(f.renames, renameWrite{owner, id, revision, draft})
	return tracking.Task{}, f.renameErr
}

func newRenameFixture(t *testing.T) *renameFixture {
	f := &renameFixture{interactionFixture: newInteractionFixture(t)}
	f.value.Priority, f.value.Labels = tracking.P2, []string{"keep", "these"}
	return f
}

// openRename opens the task summary and chooses Rename task, the action
// after Move card.
func openRename(t *testing.T, f *renameFixture) *Model {
	t.Helper()
	m := New(t.Context(), f, owner, false)
	m.height, m.width = 50, 160
	apply(m, m.openDetail(detailLocation{owner: owner, task: f.value.ID}))
	key(m, 'a', 0)
	items := m.detail().confirmation.items
	if len(items) != 2 || items[0].label != "Move card" || items[1].label != "Rename task" {
		t.Fatalf("summary actions = %+v, want Move card then Rename task", items)
	}
	contains(t, visible(m), "[2] Rename task")
	key(m, '2', 0)
	return m
}

func TestRenameTaskKeepsOtherFieldsAndFencesTheRevision(t *testing.T) {
	f := newRenameFixture(t)
	m := openRename(t, f)
	contains(t, visible(m), "New title")
	contains(t, visible(m), "> Original task_")
	key(m, 'u', tea.ModCtrl)
	enterText(m, "Renamed task  ")
	key(m, tea.KeyEnter, 0)
	contains(t, visible(m), "Title    Renamed task")
	if len(f.renames) != 0 {
		t.Fatal("rename wrote before confirmation")
	}
	submit := key(m, 'y', 0)
	if key(m, 'y', 0) != nil {
		t.Fatal("rename was reentrant")
	}
	apply(m, apply(m, submit))
	contains(t, visible(m), "Task renamed")
	want := []renameWrite{{owner, f.value.ID, 4, tracking.TaskDraft{Title: "Renamed task", Description: "Changed scope",
		Priority: tracking.P2, Labels: []string{"keep", "these"}}}}
	if !reflect.DeepEqual(f.renames, want) {
		t.Fatalf("rename wrote %+v, want %+v", f.renames, want)
	}
	if len(f.writes) != 0 {
		t.Fatalf("rename also moved the card: %+v", f.writes)
	}
}

func TestRenameTaskRejectsBlankAndUnchangedTitles(t *testing.T) {
	f := newRenameFixture(t)
	m := openRename(t, f)
	key(m, tea.KeyEnter, 0)
	key(m, 'y', 0)
	contains(t, visible(m), "Enter a different title")
	contains(t, visible(m), "> Original task_")
	key(m, 'u', tea.ModCtrl)
	enterText(m, "   ")
	key(m, tea.KeyEnter, 0)
	key(m, 'y', 0)
	contains(t, visible(m), "Enter a nonempty title")
	contains(t, visible(m), "> Original task_")
	if len(f.renames) != 0 {
		t.Fatalf("invalid title was written: %+v", f.renames)
	}
}

func TestRenameTaskPrefillDropsUntrustedControls(t *testing.T) {
	f := newRenameFixture(t)
	f.value.Title = "Bad\x1b[2Jtitle\u202e here"
	m := openRename(t, f)
	contains(t, visible(m), "> Bad[2Jtitle here_")
	key(m, tea.KeyEnter, 0)
	apply(m, apply(m, key(m, 'y', 0)))
	if len(f.renames) != 1 || f.renames[0].draft.Title != "Bad[2Jtitle here" {
		t.Fatalf("cleaned title was not offered as the rename: %+v", f.renames)
	}
}

func TestRenameTaskReportsAConflict(t *testing.T) {
	f := newRenameFixture(t)
	f.renameErr = tracking.ErrConflict
	m := openRename(t, f)
	enterText(m, " v2")
	key(m, tea.KeyEnter, 0)
	apply(m, apply(m, key(m, 'y', 0)))
	contains(t, visible(m), "Subject changed or was removed")
	if len(f.renames) != 1 || f.renames[0].draft.Title != "Original task v2" || f.renames[0].revision != 4 {
		t.Fatalf("conflicting rename sent %+v", f.renames)
	}
}

func TestRenameTaskNeedsAnUpdatingClient(t *testing.T) {
	f := newRenameFixture(t)
	m := New(t.Context(), moveOnly{f.interactionFixture}, owner, false)
	apply(m, m.openDetail(detailLocation{owner: owner, task: f.value.ID}))
	key(m, 'a', 0)
	for _, item := range m.detail().confirmation.items {
		if item.label == "Rename task" {
			t.Fatal("a client without task updates offered a rename")
		}
	}
}

// moveOnly hides the embedded daemon client's UpdateTask.
type moveOnly struct{ *interactionFixture }

func (moveOnly) UpdateTask() {}

func TestArtifactPreviewOffersNoRename(t *testing.T) {
	f := newRenameFixture(t)
	m := New(t.Context(), f, owner, false)
	m.height, m.width = 50, 160
	apply(m, m.openDetail(detailLocation{owner: owner, task: f.value.ID, panel: preview, artifact: f.artifact}))
	key(m, 'a', 0)
	if items := m.detail().confirmation.items; len(items) != 1 || items[0].label != "Move card" {
		t.Fatalf("artifact preview actions = %+v, want only Move card", items)
	}
}
