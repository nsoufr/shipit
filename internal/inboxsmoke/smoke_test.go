package inboxsmoke

import (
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

func TestLocalInboxSmoke(t *testing.T) {
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	data := t.TempDir()
	path := filepath.Join(data, "inbox.db")
	at := time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC)
	clock := func() time.Time { return at }
	db, err := store.Open(path)
	check(err)
	t.Cleanup(func() { check(db.Close()) })
	owner := project.ID(strings.Repeat("a", 64))
	local := tracking.NewLocal(db, clock)
	_, err = local.CreateProject(owner, tracking.ProjectDraft{Name: "Synthetic project"})
	check(err)
	task, err := local.CreateTask(owner, tracking.NewTask{Title: "Synthetic task"})
	check(err)
	artifacts, err := tracking.OpenArtifacts(local, data)
	check(err)
	artifact, err := artifacts.CreateArtifact(owner, task.ID, tracking.ArtifactDraft{Title: "Evidence"}, strings.NewReader("synthetic evidence"))
	check(err)
	draft := tracking.InboxDraft{
		Kind: tracking.InboxFindings, Message: "QA needs a decision", ActionHint: "Request repair", TaskID: task.ID,
		Provenance: tracking.Provenance{Source: tracking.SourceHarness, Reference: "synthetic-qa"},
		Artifacts:  []tracking.InboxArtifactRef{{ID: artifact.ID, Version: artifact.Version}},
	}
	entry, err := local.CreateInboxEntry(owner, draft)
	check(err)
	entry, err = local.AcknowledgeInboxEntry(owner, entry.ID, entry.Revision, "reader")
	check(err)
	check(db.Close())

	db, err = store.Open(path)
	check(err)
	local = tracking.NewLocal(db, clock)
	unread, err := local.ListInboxEntries(owner, tracking.InboxFilter{Unread: true}, tracking.PageRequest{})
	check(err)
	pending, err := local.ListInboxEntries(owner, tracking.InboxFilter{Unresolved: true}, tracking.PageRequest{})
	check(err)
	if len(unread.Items) != 0 || !reflect.DeepEqual(pending.Items, []tracking.InboxEntry{entry}) {
		t.Fatalf("unexpected unread and unresolved pages after restart: %+v %+v", unread, pending)
	}
	resolution := tracking.InboxResolutionInput{Actor: "reviewer", Disposition: tracking.InboxAcknowledged}
	_, err = local.ResolveInboxEntry(owner, entry.ID, 1, resolution)
	if !errors.Is(err, tracking.ErrConflict) {
		t.Fatalf("stale resolution returned %v", err)
	}
	at = at.Add(time.Minute)
	resolved, err := local.ResolveInboxEntry(owner, entry.ID, entry.Revision, resolution)
	check(err)
	got, err := local.GetInboxEntry(owner, entry.ID)
	check(err)
	unchanged, err := local.GetTask(owner, task.ID)
	check(err)
	events, err := db.Events(0, 10)
	check(err)
	if resolved.Read == nil || resolved.Resolution == nil || resolved.Revision != 3 ||
		!reflect.DeepEqual(got, resolved) || !reflect.DeepEqual(got.InboxDraft, draft) ||
		!reflect.DeepEqual(unchanged, task) || len(events) != 6 || events[5].Namespace != "inbox" {
		t.Fatalf("unexpected persisted inbox entry, workflow or event history: %+v %+v %+v", got, unchanged, events)
	}
	t.Log("real bbolt retained the inbox entry, exact artifact reference, separate read and resolution, and unchanged task state across reopen")
}
