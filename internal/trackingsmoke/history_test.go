package trackingsmoke

import (
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
	"github.com/contribyard/shipit/internal/tracking"
)

func TestTaskHistorySmoke(t *testing.T) {
	data := t.TempDir()
	path := filepath.Join(data, "history.db")
	now := time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC)
	clock := func() time.Time { return now }
	db, err := store.Open(path)
	check(t, err)
	t.Cleanup(func() { check(t, db.Close()) })
	local := tracking.NewLocal(db, clock)
	artifacts, err := tracking.OpenArtifacts(local, data)
	check(t, err)
	owner := project.ID(strings.Repeat("a", 64))
	_, err = local.CreateProject(owner, tracking.ProjectDraft{Name: "Synthetic project"})
	check(t, err)
	task, err := local.CreateTask(owner, tracking.NewTask{Title: "Synthetic incident", OriginalReport: "Initial report"})
	check(t, err)
	comment, err := local.AddComment(owner, task.ID, tracking.CommentDraft{Body: "First observation"})
	check(t, err)
	first, err := artifacts.CreateArtifact(owner, task.ID, tracking.ArtifactDraft{Title: "Evidence"}, strings.NewReader("initial file"))
	check(t, err)
	now = now.Add(time.Minute)
	next, err := artifacts.AppendArtifact(owner, task.ID, first.ID, tracking.ArtifactDraft{
		Title: "Updated evidence", Provenance: tracking.Provenance{Source: tracking.SourceHarness, Reference: "synthetic-run"},
	}, strings.NewReader("revised file"))
	check(t, err)
	_, err = local.UpdateTask(owner, task.ID, task.Revision, tracking.TaskDraft{Title: "Clarified incident", Description: "Edited report"})
	check(t, err)
	check(t, db.Close())

	db, err = store.Open(path)
	check(t, err)
	local = tracking.NewLocal(db, clock)
	artifacts, err = tracking.OpenArtifacts(local, data)
	check(t, err)
	reopened, err := local.GetTask(owner, task.ID)
	check(t, err)
	persistedComment, err := local.GetComment(owner, task.ID, comment.ID)
	check(t, err)
	history, err := artifacts.ListArtifactVersions(owner, task.ID, first.ID, tracking.PageRequest{})
	check(t, err)
	if reopened.OriginalReport != task.OriginalReport || persistedComment != comment || comment.Provenance.Source != tracking.SourceUnknown ||
		len(history.Items) != 2 || history.Items[0] != first || history.Items[1] != next || first.ID != next.ID {
		t.Fatalf("unexpected task history after restart: %+v, %+v, %+v", reopened, persistedComment, history)
	}
	for i, want := range []string{"initial file", "revised file"} {
		content, err := artifacts.OpenArtifactContent(owner, task.ID, first.ID, uint64(i+1))
		check(t, err)
		body, err := io.ReadAll(content)
		check(t, err)
		check(t, content.Close())
		if string(body) != want {
			t.Fatalf("revision %d has unexpected content %q", i+1, body)
		}
	}
	events, err := db.Events(0, 10)
	check(t, err)
	if len(events) != 6 {
		t.Fatalf("expected six committed events, got %d", len(events))
	}
	t.Log("local comments, unknown provenance, both artifact versions and their private files, the original report, and audit history survived a database restart")
}
