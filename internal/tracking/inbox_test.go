package tracking

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
)

func newInboxDraft() InboxDraft {
	return InboxDraft{
		Kind: InboxDecision, Message: "Review the proposed change", ActionHint: "Release build",
		Provenance: Provenance{Source: SourceHarness, Author: "synthetic investigator", Reference: "run-7"},
	}
}

func createInbox(t *testing.T, local *Local, owner project.ID, draft InboxDraft) InboxEntry {
	t.Helper()
	entry, err := local.CreateInboxEntry(owner, draft)
	require(t, err)
	return entry
}

func inboxEvents(t *testing.T, db *store.Store) []store.Event {
	t.Helper()
	events, err := db.Events(0, 1000)
	require(t, err)
	return events
}

func TestInboxPersistsIndependentActionsAndLeavesWorkflowAlone(t *testing.T) {
	data := t.TempDir()
	path := filepath.Join(data, "inbox.db")
	db := openFixture(t, path)
	now := fixtureTime.In(time.FixedZone("fixture", -3*60*60))
	local := NewLocal(db, func() time.Time { return now })
	owner := projectID(1)
	createProject(t, local, owner)
	task := shape(t, local, createTask(t, local, owner))
	artifacts, err := OpenArtifacts(local, data)
	require(t, err)
	plan := planArtifact(t, artifacts, task)
	draft := newInboxDraft()
	draft.TaskID = task.ID
	draft.Artifacts = []InboxArtifactRef{{ID: plan.ArtifactID, Version: 1}}
	expectedRef := draft.Artifacts[0]
	startEvents := len(inboxEvents(t, db))
	entry := createInbox(t, local, owner, draft)
	if !entry.ID.Valid() {
		t.Fatalf("invalid stable ID %q", entry.ID)
	}
	assertEqual(t, entry, InboxEntry{
		ID: entry.ID, ProjectID: owner, InboxDraft: draft, Revision: 1,
		CreatedAt: fixtureTime, UpdatedAt: fixtureTime,
	})
	draft.Artifacts[0] = InboxArtifactRef{}
	assertEqual(t, entry.Artifacts[0], expectedRef)
	stable := entry
	stable.Artifacts = slices.Clone(entry.Artifacts)
	entry.Artifacts[0] = InboxArtifactRef{}
	got, err := local.GetInboxEntry(owner, entry.ID)
	require(t, err)
	assertEqual(t, got, stable)
	page, err := local.ListInboxEntries(owner, InboxFilter{Unread: true, Unresolved: true}, PageRequest{})
	require(t, err)
	assertEqual(t, page.Items, []InboxEntry{stable})
	assertEqual(t, len(inboxEvents(t, db)), startEvents+1)

	now = now.Add(time.Minute)
	resolution := InboxResolutionInput{Actor: "reviewer", Disposition: InboxAcknowledged, Note: "I saw the suggestion"}
	resolved, err := local.ResolveInboxEntry(owner, entry.ID, 1, resolution)
	require(t, err)
	assertEqual(t, resolved.Read, (*InboxRead)(nil))
	assertEqual(t, resolved.Resolution, &InboxResolution{InboxResolutionInput: resolution, At: now.UTC(), Revision: 2})
	assertEqual(t, resolved.UpdatedAt, now.UTC())
	page, err = local.ListInboxEntries(owner, InboxFilter{Unread: true}, PageRequest{})
	require(t, err)
	assertEqual(t, page.Items, []InboxEntry{resolved})
	page, err = local.ListInboxEntries(owner, InboxFilter{Unresolved: true}, PageRequest{})
	require(t, err)
	assertEqual(t, page.Items, []InboxEntry{})

	before := len(inboxEvents(t, db))
	require(t, db.Close())
	db = openFixture(t, path)
	local = NewLocal(db, func() time.Time { t.Fatal("read and no-op cannot consult the clock"); return time.Time{} })
	got, err = local.GetInboxEntry(owner, entry.ID)
	require(t, err)
	assertEqual(t, got, resolved)
	got.Resolution.Note = "caller edit"
	got, err = local.ResolveInboxEntry(owner, entry.ID, 2, resolution)
	require(t, err)
	assertEqual(t, got, resolved)
	_, err = local.ResolveInboxEntry(owner, entry.ID, 1, resolution)
	assertError(t, err, ErrConflict)
	_, err = local.ResolveInboxEntry(owner, entry.ID, 2, InboxResolutionInput{Actor: "reviewer", Disposition: InboxDismissed})
	assertError(t, err, ErrConflict)
	assertEqual(t, len(inboxEvents(t, db)), before)

	now = now.Add(-time.Hour)
	local = NewLocal(db, func() time.Time { return now })
	acknowledged, err := local.AcknowledgeInboxEntry(owner, entry.ID, 2, "reader")
	require(t, err)
	assertEqual(t, acknowledged.Read, &InboxRead{Actor: "reader", At: resolved.UpdatedAt, Revision: 3})
	assertEqual(t, acknowledged.UpdatedAt, resolved.UpdatedAt)
	assertEqual(t, acknowledged.Revision, uint64(3))
	assertEqual(t, acknowledged.InboxDraft, stable.InboxDraft)
	assertEqual(t, acknowledged.Resolution, resolved.Resolution)
	require(t, db.Close())
	db = openFixture(t, path)
	local = NewLocal(db, func() time.Time {
		t.Fatal("get and repeated acknowledgement cannot consult the clock")
		return time.Time{}
	})
	got, err = local.GetInboxEntry(owner, entry.ID)
	require(t, err)
	assertEqual(t, got, acknowledged)
	got.Read.Actor = "caller edit"
	got, err = local.AcknowledgeInboxEntry(owner, entry.ID, 3, "another reader")
	require(t, err)
	assertEqual(t, got, acknowledged)
	_, err = local.AcknowledgeInboxEntry(owner, entry.ID, 2, "reader")
	assertError(t, err, ErrConflict)

	taskAfter, err := local.GetTask(owner, task.ID)
	require(t, err)
	assertEqual(t, taskAfter, task)
	decisions, err := local.ListTaskDecisions(owner, task.ID, PageRequest{})
	require(t, err)
	assertEqual(t, len(decisions.Items), 0)
	_, err = local.TransitionTask(owner, task.ID, task.Revision, StartBuild, task.PR)
	assertError(t, err, ErrTransition)
	events := inboxEvents(t, db)[startEvents:]
	wantEvents := []InboxEvent{
		{Kind: "inbox.created", ProjectID: owner, EntryID: entry.ID, TaskID: task.ID, Revision: 1, At: fixtureTime},
		{Kind: "inbox.resolved", ProjectID: owner, EntryID: entry.ID, TaskID: task.ID, Revision: 2, At: resolved.UpdatedAt},
		{Kind: "inbox.read", ProjectID: owner, EntryID: entry.ID, TaskID: task.ID, Revision: 3, At: resolved.UpdatedAt},
	}
	assertEqual(t, len(events), len(wantEvents))
	for i, event := range events {
		assertEqual(t, event.Namespace, "inbox")
		var got InboxEvent
		require(t, json.Unmarshal(event.Data, &got))
		assertEqual(t, got, wantEvents[i])
		if bytes.Contains(event.Data, []byte(draft.Message)) || bytes.Contains(event.Data, []byte(resolution.Note)) {
			t.Fatal("event duplicates immutable message or disposition note")
		}
	}
}

func TestInboxScopesAndReferences(t *testing.T) {
	local, _, artifacts, owner, task := workflowFixture(t)
	other := projectID(2)
	createProject(t, local, other)
	foreign := createTask(t, local, other)
	sibling := createTask(t, local, owner)
	plan := planArtifact(t, artifacts, task)
	second, err := artifacts.AppendArtifact(owner, task.ID, plan.ArtifactID, ArtifactDraft{Title: "New plan"}, strings.NewReader("second"))
	require(t, err)

	draft := newInboxDraft()
	_, err = local.CreateInboxEntry(projectID(3), draft)
	assertError(t, err, ErrNotFound)
	_, err = local.CreateInboxEntry("bad", draft)
	assertError(t, err, ErrInvalid)
	draft.TaskID = foreign.ID
	_, err = local.CreateInboxEntry(owner, draft)
	assertError(t, err, ErrNotFound)
	draft.TaskID = ""
	draft.Artifacts = []InboxArtifactRef{{ID: plan.ArtifactID, Version: 1}}
	_, err = local.CreateInboxEntry(owner, draft)
	assertError(t, err, ErrInvalid)
	draft.TaskID = foreign.ID
	_, err = local.CreateInboxEntry(other, draft)
	assertError(t, err, ErrNotFound)
	draft.TaskID = sibling.ID
	_, err = local.CreateInboxEntry(owner, draft)
	assertError(t, err, ErrNotFound)
	draft.TaskID = task.ID
	draft.Artifacts[0].Version = 3
	_, err = local.CreateInboxEntry(owner, draft)
	assertError(t, err, ErrNotFound)
	draft.Artifacts[0].Version = 1
	draft.Artifacts = append(draft.Artifacts, InboxArtifactRef{ID: second.ID, Version: second.Version})
	entry := createInbox(t, local, owner, draft)
	_, err = local.GetInboxEntry(other, entry.ID)
	assertError(t, err, ErrNotFound)
	_, err = local.AcknowledgeInboxEntry(other, entry.ID, 1, "reader")
	assertError(t, err, ErrNotFound)
	_, err = local.ResolveInboxEntry(other, entry.ID, 1, InboxResolutionInput{Actor: "reader", Disposition: InboxDismissed})
	assertError(t, err, ErrNotFound)
	_, err = local.GetInboxEntry(owner, "bad")
	assertError(t, err, ErrInvalid)
	_, err = local.GetInboxEntry("bad", entry.ID)
	assertError(t, err, ErrInvalid)
	page, err := local.ListInboxEntries(other, InboxFilter{}, PageRequest{})
	require(t, err)
	assertEqual(t, page.Items, []InboxEntry{})
	_, err = local.ListInboxEntries(projectID(3), InboxFilter{}, PageRequest{})
	assertError(t, err, ErrNotFound)
	_, err = local.ListInboxEntries("bad", InboxFilter{}, PageRequest{})
	assertError(t, err, ErrInvalid)

	version, err := artifacts.AppendArtifact(owner, task.ID, plan.ArtifactID, ArtifactDraft{Title: "Later plan"}, strings.NewReader("third"))
	require(t, err)
	assertEqual(t, version.Version, uint64(3))
	got, err := local.GetInboxEntry(owner, entry.ID)
	require(t, err)
	assertEqual(t, got, entry)
	original, err := artifacts.getVersion(owner, task.ID, plan.ArtifactID, 1)
	require(t, err)
	require(t, os.Remove(filepath.Join(artifacts.dataDir, artifactsDirectory, original.blobName())))
	got, err = local.GetInboxEntry(owner, entry.ID)
	require(t, err)
	assertEqual(t, got, entry)
}

func TestInboxValidationAndClocks(t *testing.T) {
	local, db := backendFixture(t)
	owner := projectID(1)
	createProject(t, local, owner)
	task := createTask(t, local, owner)
	initialEvents := inboxEvents(t, db)
	tests := map[string]func(*InboxDraft){
		"unknown kind":            func(d *InboxDraft) { d.Kind = "other" },
		"empty message":           func(d *InboxDraft) { d.Message = " \t\n" },
		"invalid encoding":        func(d *InboxDraft) { d.Message = "\xff" },
		"large message":           func(d *InboxDraft) { d.Message = strings.Repeat("x", 8193) },
		"large hint":              func(d *InboxDraft) { d.ActionHint = strings.Repeat("x", 1025) },
		"invalid hint":            func(d *InboxDraft) { d.ActionHint = "\xff" },
		"invalid provenance":      func(d *InboxDraft) { d.Provenance.Source = "forged" },
		"large provenance":        func(d *InboxDraft) { d.Provenance.Reference = strings.Repeat("x", 1025) },
		"large provenance author": func(d *InboxDraft) { d.Provenance.Author = strings.Repeat("x", 257) },
		"invalid task":            func(d *InboxDraft) { d.TaskID = "bad" },
		"too many artifacts":      func(d *InboxDraft) { d.TaskID = task.ID; d.Artifacts = make([]InboxArtifactRef, 17) },
		"invalid artifact ID": func(d *InboxDraft) {
			d.TaskID = task.ID
			d.Artifacts = []InboxArtifactRef{{ID: "bad", Version: 1}}
		},
		"invalid artifact version": func(d *InboxDraft) {
			d.TaskID = task.ID
			d.Artifacts = []InboxArtifactRef{{ID: ArtifactID(task.ID)}}
		},
		"duplicate artifact": func(d *InboxDraft) {
			d.TaskID = task.ID
			ref := InboxArtifactRef{ID: ArtifactID(task.ID), Version: 1}
			d.Artifacts = []InboxArtifactRef{ref, ref}
		},
	}
	for name, edit := range tests {
		t.Run(name, func(t *testing.T) {
			draft := newInboxDraft()
			edit(&draft)
			_, err := local.CreateInboxEntry(owner, draft)
			assertError(t, err, ErrInvalid)
		})
	}
	for _, invalid := range []time.Time{{}, time.Date(0, 12, 31, 23, 59, 59, 0, time.UTC), time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC)} {
		local.now = func() time.Time { return invalid }
		_, err := local.CreateInboxEntry(owner, newInboxDraft())
		assertError(t, err, ErrInvalid)
	}
	assertEqual(t, inboxEvents(t, db), initialEvents)
	local.now = func() time.Time { return fixtureTime }
	draft := newInboxDraft()
	draft.Provenance = Provenance{}
	draft.Message = strings.Repeat("x", 8192)
	draft.Artifacts = []InboxArtifactRef{}
	entry := createInbox(t, local, owner, draft)
	assertEqual(t, entry.Provenance.Source, SourceUnknown)
	decoded, err := local.GetInboxEntry(owner, entry.ID)
	require(t, err)
	assertEqual(t, decoded, entry)
	_, err = local.AcknowledgeInboxEntry(owner, entry.ID, 0, "reader")
	assertError(t, err, ErrInvalid)
	for _, actor := range []string{" ", "\xff", strings.Repeat("x", 257)} {
		_, err := local.AcknowledgeInboxEntry(owner, entry.ID, 1, actor)
		assertError(t, err, ErrInvalid)
	}
	for _, resolution := range []InboxResolutionInput{
		{Actor: "reader", Disposition: "authorized"},
		{Actor: "reader", Disposition: InboxDismissed, Note: strings.Repeat("x", 2049)},
		{Actor: "reader", Disposition: InboxDismissed, Note: "\xff"},
		{Actor: "", Disposition: InboxDismissed},
	} {
		_, err := local.ResolveInboxEntry(owner, entry.ID, 1, resolution)
		assertError(t, err, ErrInvalid)
	}
	_, err = local.ResolveInboxEntry(owner, entry.ID, 0, InboxResolutionInput{Actor: "reader", Disposition: InboxDismissed})
	assertError(t, err, ErrInvalid)
	local.now = func() time.Time { return time.Time{} }
	_, err = local.AcknowledgeInboxEntry(owner, entry.ID, 1, "reader")
	assertError(t, err, ErrInvalid)
	_, err = local.ResolveInboxEntry(owner, entry.ID, 1, InboxResolutionInput{Actor: "reader", Disposition: InboxDismissed})
	assertError(t, err, ErrInvalid)
	assertEqual(t, len(inboxEvents(t, db)), len(initialEvents)+1)
}

func TestInboxConcurrentCASAndFailedWrites(t *testing.T) {
	path := filepath.Join(t.TempDir(), "inbox.db")
	db := openFixture(t, path)
	local := NewLocal(db, func() time.Time { return fixtureTime })
	owner := projectID(1)
	createProject(t, local, owner)
	entry := createInbox(t, local, owner, newInboxDraft())
	start := make(chan struct{}, 2)
	release := make(chan struct{})
	concurrent := NewLocal(db, func() time.Time { start <- struct{}{}; <-release; return fixtureTime })
	results := make(chan error, 2)
	var wait sync.WaitGroup
	wait.Go(func() {
		_, err := concurrent.AcknowledgeInboxEntry(owner, entry.ID, 1, "reader")
		results <- err
	})
	wait.Go(func() {
		_, err := concurrent.ResolveInboxEntry(owner, entry.ID, 1, InboxResolutionInput{Actor: "resolver", Disposition: InboxDismissed})
		results <- err
	})
	for range 2 {
		select {
		case <-start:
		case err := <-results:
			close(release)
			wait.Wait()
			t.Fatalf("an operation returned before reaching the clock: %v", err)
		case <-time.After(5 * time.Second):
			close(release)
			t.Fatal("concurrent operation did not reach the clock")
		}
	}
	close(release)
	wait.Wait()
	first, second := <-results, <-results
	if !(first == nil && errors.Is(second, ErrConflict) || second == nil && errors.Is(first, ErrConflict)) {
		t.Fatalf("expected one commit and one conflict, got %v and %v", first, second)
	}
	saved, err := local.GetInboxEntry(owner, entry.ID)
	require(t, err)
	if saved.Revision != 2 || (saved.Read == nil) == (saved.Resolution == nil) {
		t.Fatalf("concurrent revisions did not isolate actions: %+v", saved)
	}
	before := inboxEvents(t, db)
	assertEqual(t, len(before), 3)

	local.now = func() time.Time { require(t, db.Close()); return fixtureTime.Add(time.Minute) }
	if saved.Read == nil {
		_, err = local.AcknowledgeInboxEntry(owner, entry.ID, 2, "reader")
	} else {
		_, err = local.ResolveInboxEntry(owner, entry.ID, 2, InboxResolutionInput{Actor: "resolver", Disposition: InboxDismissed})
	}
	assertError(t, err, store.ErrClosed)
	_, err = local.GetInboxEntry(owner, entry.ID)
	assertError(t, err, store.ErrClosed)
	_, err = local.ListInboxEntries(owner, InboxFilter{}, PageRequest{})
	assertError(t, err, store.ErrClosed)

	db = openFixture(t, path)
	local = NewLocal(db, func() time.Time { require(t, db.Close()); return fixtureTime.Add(time.Minute) })
	_, err = local.CreateInboxEntry(owner, newInboxDraft())
	assertError(t, err, store.ErrClosed)

	db = openFixture(t, path)
	local = NewLocal(db, func() time.Time { return fixtureTime.Add(time.Minute) })
	got, err := local.GetInboxEntry(owner, entry.ID)
	require(t, err)
	assertEqual(t, got, saved)
	page, err := local.ListInboxEntries(owner, InboxFilter{}, PageRequest{})
	require(t, err)
	assertEqual(t, page.Items, []InboxEntry{saved})
	assertEqual(t, inboxEvents(t, db), before)
}

func TestInboxWritesCompareProjectTaskAndArtifactMetadata(t *testing.T) {
	local, db, artifacts, owner, task := workflowFixture(t)
	plan := planArtifact(t, artifacts, task)
	draft := newInboxDraft()
	draft.TaskID = task.ID
	draft.Artifacts = []InboxArtifactRef{{ID: plan.ArtifactID, Version: 1}}
	before := inboxEvents(t, db)
	changedDuringCreate := NewLocal(db, func() time.Time {
		_, err := local.UpdateTask(owner, task.ID, task.Revision, TaskDraft{Title: "Concurrent task update"})
		require(t, err)
		return fixtureTime
	})
	_, err := changedDuringCreate.CreateInboxEntry(owner, draft)
	assertError(t, err, ErrConflict)
	page, err := local.ListInboxEntries(owner, InboxFilter{}, PageRequest{})
	require(t, err)
	assertEqual(t, page.Items, []InboxEntry{})
	assertEqual(t, len(inboxEvents(t, db)), len(before)+1)

	entry := createInbox(t, local, owner, draft)
	before = inboxEvents(t, db)
	changedDuringResolution := NewLocal(db, func() time.Time {
		_, err := artifacts.AppendArtifact(owner, task.ID, plan.ArtifactID, ArtifactDraft{Title: "Concurrent evidence"}, strings.NewReader("v2"))
		require(t, err)
		return fixtureTime
	})
	resolution := InboxResolutionInput{Actor: "resolver", Disposition: InboxDismissed}
	_, err = changedDuringResolution.ResolveInboxEntry(owner, entry.ID, 1, resolution)
	assertError(t, err, ErrConflict)
	got, err := local.GetInboxEntry(owner, entry.ID)
	require(t, err)
	assertEqual(t, got, entry)
	assertEqual(t, len(inboxEvents(t, db)), len(before)+1)

	project, err := local.GetProject(owner)
	require(t, err)
	changedDuringAcknowledgement := NewLocal(db, func() time.Time {
		_, err := local.UpdateProject(owner, project.Revision, ProjectDraft{Name: "Concurrent project update"})
		require(t, err)
		return fixtureTime
	})
	_, err = changedDuringAcknowledgement.AcknowledgeInboxEntry(owner, entry.ID, 1, "reader")
	assertError(t, err, ErrConflict)
	assertEqual(t, len(inboxEvents(t, db)), len(before)+2)
	got, err = local.GetInboxEntry(owner, entry.ID)
	require(t, err)
	assertEqual(t, got, entry)
	resolved, err := local.ResolveInboxEntry(owner, entry.ID, 1, resolution)
	require(t, err)
	assertEqual(t, resolved.Artifacts, entry.Artifacts)
	assertEqual(t, resolved.Resolution.InboxResolutionInput, resolution)
}

func TestInboxPaginationScansBoundedRowsAndBindsCursors(t *testing.T) {
	local, db := backendFixture(t)
	owner, other := projectID(1), projectID(2)
	createProject(t, local, owner)
	createProject(t, local, other)
	entries := make([]InboxEntry, 0, MaxPageSize+3)
	for range cap(entries) {
		entries = append(entries, createInbox(t, local, owner, newInboxDraft()))
	}
	slices.SortFunc(entries, func(a, b InboxEntry) int { return strings.Compare(string(a.ID), string(b.ID)) })
	for i := range MaxPageSize + 1 {
		entry := entries[i]
		read, err := local.AcknowledgeInboxEntry(owner, entry.ID, 1, "reader")
		require(t, err)
		if read.Resolution != nil || read.Read == nil || read.Read.Revision != 2 {
			t.Fatalf("reading changed resolution: %+v", read)
		}
		entries[i] = read
	}
	target := entries[MaxPageSize+1]
	resolved, err := local.ResolveInboxEntry(owner, target.ID, 1, InboxResolutionInput{Actor: "reader", Disposition: InboxDismissed})
	require(t, err)
	entries[MaxPageSize+1] = resolved
	before := inboxEvents(t, db)
	local.now = func() time.Time { t.Fatal("listing cannot consult the clock"); return time.Time{} }

	all, err := local.ListInboxEntries(owner, InboxFilter{}, PageRequest{Limit: MaxPageSize})
	require(t, err)
	assertEqual(t, all.Items, entries[:MaxPageSize])
	tail, err := local.ListInboxEntries(owner, InboxFilter{}, PageRequest{Cursor: all.NextCursor})
	require(t, err)
	assertEqual(t, tail, Page[InboxEntry]{Items: entries[MaxPageSize:]})

	filter := InboxFilter{Unread: true, Unresolved: true}
	var got []InboxEntry
	var cursor string
	for i := range 3 {
		page, err := local.ListInboxEntries(owner, filter, PageRequest{Limit: 1, Cursor: cursor})
		require(t, err)
		if i == 0 {
			assertEqual(t, page.Items, []InboxEntry{})
			if page.NextCursor == "" {
				t.Fatal("filtered traversal ended before a later match")
			}
			_, err = local.ListInboxEntries(other, filter, PageRequest{Cursor: page.NextCursor})
			assertError(t, err, ErrInvalid)
			_, err = local.ListInboxEntries(owner, InboxFilter{Unread: true}, PageRequest{Cursor: page.NextCursor})
			assertError(t, err, ErrInvalid)
		}
		got = append(got, page.Items...)
		if page.NextCursor == "" {
			break
		}
		if cursor == page.NextCursor {
			t.Fatal("cursor did not move forward")
		}
		cursor = page.NextCursor
	}
	assertEqual(t, got, entries[MaxPageSize+2:])
	_, err = local.ListInboxEntries(owner, InboxFilter{}, PageRequest{Limit: -1})
	assertError(t, err, ErrInvalid)
	_, err = local.ListInboxEntries(owner, InboxFilter{}, PageRequest{Limit: MaxPageSize + 1})
	assertError(t, err, ErrInvalid)
	_, err = local.ListInboxEntries(owner, InboxFilter{}, PageRequest{Cursor: "invalid"})
	assertError(t, err, ErrInvalid)
	prefix, _, _ := strings.Cut(all.NextCursor, ":")
	_, err = local.ListInboxEntries(owner, InboxFilter{}, PageRequest{Cursor: prefix + ":" + strings.Repeat("z", 32)})
	assertError(t, err, ErrInvalid)

	page, err := local.ListInboxEntries(owner, InboxFilter{Unread: true}, PageRequest{})
	require(t, err)
	page, err = local.ListInboxEntries(owner, InboxFilter{Unread: true}, PageRequest{Cursor: page.NextCursor})
	require(t, err)
	assertEqual(t, page, Page[InboxEntry]{Items: entries[MaxPageSize+1:]})
	page, err = local.ListInboxEntries(owner, InboxFilter{Unresolved: true}, PageRequest{Limit: 1})
	require(t, err)
	assertEqual(t, page.Items, entries[:1])
	assertEqual(t, inboxEvents(t, db), before)
}

func TestInboxRejectsCorruptRowsBeforeActionsOrFiltering(t *testing.T) {
	local, db := backendFixture(t)
	owner := projectID(1)
	createProject(t, local, owner)
	entry := createInbox(t, local, owner, newInboxDraft())
	entry, err := local.AcknowledgeInboxEntry(owner, entry.ID, 1, "reader")
	require(t, err)
	entry, err = local.ResolveInboxEntry(owner, entry.ID, 2, InboxResolutionInput{Actor: "resolver", Disposition: InboxDismissed})
	require(t, err)
	key := string(entry.ID)
	namespace := "inbox.entries." + string(owner)
	valid, err := db.Get(namespace, key)
	require(t, err)
	reject := func(t *testing.T, damaged []byte) {
		t.Helper()
		overwriteHistory(t, db, namespace, key, damaged)
		before := inboxEvents(t, db)
		_, err := local.GetInboxEntry(owner, entry.ID)
		assertError(t, err, store.ErrCorrupt)
		_, err = local.ListInboxEntries(owner, InboxFilter{Unread: true, Unresolved: true}, PageRequest{})
		assertError(t, err, store.ErrCorrupt)
		_, err = local.AcknowledgeInboxEntry(owner, entry.ID, 3, "reader")
		assertError(t, err, store.ErrCorrupt)
		_, err = local.ResolveInboxEntry(owner, entry.ID, 3, InboxResolutionInput{Actor: "resolver", Disposition: InboxDismissed})
		assertError(t, err, store.ErrCorrupt)
		raw, err := db.Get(namespace, key)
		require(t, err)
		assertEqual(t, raw, damaged)
		assertEqual(t, inboxEvents(t, db), before)
	}
	for name, edit := range map[string]func(map[string]any){
		"unknown member":     func(row map[string]any) { row["unknown"] = true },
		"foreign identity":   func(row map[string]any) { row["id"] = taskID(8) },
		"foreign scope":      func(row map[string]any) { row["project_id"] = projectID(2) },
		"bad task identity":  func(row map[string]any) { row["task_id"] = "../other" },
		"missing message":    func(row map[string]any) { delete(row, "message") },
		"invalid kind":       func(row map[string]any) { row["kind"] = "foreign" },
		"missing provenance": func(row map[string]any) { delete(row, "provenance") },
		"orphaned action":    func(row map[string]any) { delete(row, "read") },
		"before creation":    func(row map[string]any) { row["created_at"] = fixtureTime.Add(time.Second) },
		"non-UTC":            func(row map[string]any) { row["created_at"] = fixtureTime.In(time.FixedZone("offset", 3600)) },
		"duplicate revision": func(row map[string]any) { row["read"].(map[string]any)["revision"] = 3 },
		"missing actor":      func(row map[string]any) { delete(row["read"].(map[string]any), "actor") },
		"wrong disposition":  func(row map[string]any) { row["resolution"].(map[string]any)["disposition"] = "released" },
		"tampered update":    func(row map[string]any) { row["updated_at"] = fixtureTime.Add(time.Second) },
		"backdated resolution": func(row map[string]any) {
			row["updated_at"] = fixtureTime.Add(2 * time.Second)
			row["read"].(map[string]any)["at"] = fixtureTime.Add(2 * time.Second)
			row["resolution"].(map[string]any)["at"] = fixtureTime.Add(time.Second)
		},
	} {
		t.Run(name, func(t *testing.T) {
			var row map[string]any
			require(t, json.Unmarshal(valid, &row))
			edit(row)
			value, err := json.Marshal(row)
			require(t, err)
			reject(t, value)
		})
	}
	reject(t, bytes.Replace(valid, []byte("{"), []byte(`{"message":"forged",`), 1))
	reject(t, []byte("not JSON"))

	overwriteHistory(t, db, namespace, key, valid)
	overwriteHistory(t, db, namespace, "not-an-id", valid)
	_, err = local.ListInboxEntries(owner, InboxFilter{}, PageRequest{})
	assertError(t, err, store.ErrCorrupt)
}

func TestInboxDetectsMissingAndCorruptReferenceMetadata(t *testing.T) {
	local, db, artifacts, owner, task := workflowFixture(t)
	plan := planArtifact(t, artifacts, task)
	draft := newInboxDraft()
	draft.TaskID = task.ID
	draft.Artifacts = []InboxArtifactRef{{ID: plan.ArtifactID, Version: 1}}
	entry := createInbox(t, local, owner, draft)
	for _, target := range []struct{ namespace, key string }{
		{projectNamespace, string(owner)},
		{taskNamespace(owner), string(task.ID)},
		{historyNamespace("artifacts", owner, task.ID), string(plan.ArtifactID)},
		{artifactVersionNamespace(owner, task.ID, plan.ArtifactID), versionKey(1)},
	} {
		t.Run(target.namespace, func(t *testing.T) {
			raw, err := db.Get(target.namespace, target.key)
			require(t, err)
			change := store.Change{Namespace: target.namespace, Key: target.key, Delete: true}
			require(t, db.Write([]store.Change{change}, []store.NewEvent{{Namespace: "fixture"}}))
			_, err = local.GetInboxEntry(owner, entry.ID)
			assertError(t, err, store.ErrCorrupt)
			_, err = local.ListInboxEntries(owner, InboxFilter{}, PageRequest{})
			assertError(t, err, store.ErrCorrupt)
			overwriteHistory(t, db, target.namespace, target.key, []byte("broken reference metadata"))
			_, err = local.GetInboxEntry(owner, entry.ID)
			assertError(t, err, store.ErrCorrupt)
			overwriteHistory(t, db, target.namespace, target.key, raw)
		})
	}
	got, err := local.GetInboxEntry(owner, entry.ID)
	require(t, err)
	assertEqual(t, got, entry)
}

func TestInboxPreservesArtifactReferenceSnapshotAcrossClock(t *testing.T) {
	local, db, artifacts, owner, task := workflowFixture(t)
	plan := planArtifact(t, artifacts, task)
	ref := InboxArtifactRef{ID: plan.ArtifactID, Version: 1}
	draft := newInboxDraft()
	draft.TaskID = task.ID
	draft.Artifacts = []InboxArtifactRef{ref}
	clock := func() time.Time {
		draft.Artifacts[0] = InboxArtifactRef{ID: ArtifactID(taskID(71)), Version: 1}
		return fixtureTime
	}
	entry := createInbox(t, NewLocal(db, clock), owner, draft)
	assertEqual(t, entry.Artifacts, []InboxArtifactRef{ref})
	got, err := local.GetInboxEntry(owner, entry.ID)
	require(t, err)
	assertEqual(t, got, entry)
}
