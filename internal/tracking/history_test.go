package tracking

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/store"
)

func historyFixture(t *testing.T) (*Local, *Artifacts, *store.Store, Task, string) {
	t.Helper()
	data := t.TempDir()
	db := openFixture(t, filepath.Join(data, "history.db"))
	local := NewLocal(db, func() time.Time { return fixtureTime })
	createProject(t, local, projectID(1))
	task := createTask(t, local, projectID(1))
	artifacts, err := OpenArtifacts(local, data)
	require(t, err)
	return local, artifacts, db, task, data
}

func TestHistorySurvivesReopen(t *testing.T) {
	local, artifacts, db, task, data := historyFixture(t)
	owner := task.ProjectID
	var backend TrackingBackend = local
	comment, err := backend.AddComment(owner, task.ID, CommentDraft{Body: "Observations from intake"})
	require(t, err)
	assertEqual(t, comment.Provenance, Provenance{Source: SourceUnknown})
	assertEqual(t, comment.RecordedAt, fixtureTime)
	secondComment, err := backend.AddComment(owner, task.ID, CommentDraft{
		Body: "A newer comment", Provenance: Provenance{Source: SourceHuman, Author: "reporter"},
	})
	require(t, err)
	if comment.ID == secondComment.ID {
		t.Fatal("comments share an ID")
	}

	body := bytes.Repeat([]byte{0x93, 0x00, 0xfe, 0x01}, 512*1024)
	initial, err := artifacts.CreateArtifact(owner, task.ID, ArtifactDraft{Title: "Original evidence"}, bytes.NewReader(body))
	require(t, err)
	digest := sha256.Sum256(body)
	assertEqual(t, initial.SHA256, hex.EncodeToString(digest[:]))
	assertEqual(t, initial.Size, int64(len(body)))
	assertEqual(t, initial.Provenance, Provenance{Source: SourceUnknown})
	assertEqual(t, initial.Version, uint64(1))
	assertEqual(t, initial.RecordedAt, fixtureTime)
	provenance := Provenance{Source: SourceHarness, Author: "synthetic reviewer", Reference: "run-2"}
	local.now = func() time.Time { return fixtureTime.Add(-time.Hour) }
	next, err := artifacts.AppendArtifact(owner, task.ID, initial.ID, ArtifactDraft{Title: "Revised evidence", Provenance: provenance}, strings.NewReader("synthetic revision"))
	require(t, err)
	assertEqual(t, next.Version, uint64(2))
	assertEqual(t, next.ID, initial.ID)
	assertEqual(t, next.RecordedAt, fixtureTime)
	assertEqual(t, next.Provenance, provenance)
	_, err = local.UpdateTask(owner, task.ID, task.Revision, TaskDraft{Title: "Revised task", Description: "New description"})
	require(t, err)
	require(t, db.Close())

	db = openFixture(t, filepath.Join(data, "history.db"))
	local = NewLocal(db, func() time.Time { return fixtureTime })
	artifacts, err = OpenArtifacts(local, data)
	require(t, err)
	reopened, err := local.GetTask(owner, task.ID)
	require(t, err)
	assertEqual(t, reopened.OriginalReport, task.OriginalReport)
	comments, err := local.ListComments(owner, task.ID, PageRequest{Limit: 1})
	require(t, err)
	if len(comments.Items) != 1 || comments.NextCursor == "" {
		t.Fatalf("first comment page: %+v", comments)
	}
	moreComments, err := local.ListComments(owner, task.ID, PageRequest{Cursor: comments.NextCursor})
	require(t, err)
	gotComment, err := local.GetComment(owner, task.ID, secondComment.ID)
	require(t, err)
	assertEqual(t, gotComment, secondComment)
	if len(moreComments.Items) != 1 || moreComments.NextCursor != "" || comments.Items[0].ID >= moreComments.Items[0].ID ||
		!((comments.Items[0] == comment && moreComments.Items[0] == secondComment) ||
			(comments.Items[0] == secondComment && moreComments.Items[0] == comment)) {
		t.Fatalf("comment pages changed on reopen: %+v, %+v", comments, moreComments)
	}
	heads, err := artifacts.ListArtifacts(owner, task.ID, PageRequest{})
	require(t, err)
	assertEqual(t, heads.Items, []ArtifactVersion{next})
	first, err := artifacts.ListArtifactVersions(owner, task.ID, initial.ID, PageRequest{Limit: 1})
	require(t, err)
	assertEqual(t, first.Items, []ArtifactVersion{initial})
	later, err := artifacts.ListArtifactVersions(owner, task.ID, initial.ID, PageRequest{Cursor: first.NextCursor})
	require(t, err)
	assertEqual(t, later, Page[ArtifactVersion]{Items: []ArtifactVersion{next}})
	got, err := artifacts.GetArtifactVersion(owner, task.ID, initial.ID, 1)
	require(t, err)
	assertEqual(t, got, initial)
	assertEqual(t, readArtifact(t, artifacts, initial), body)
	assertEqual(t, string(readArtifact(t, artifacts, next)), "synthetic revision")

	rows, err := db.Scan(artifactVersionNamespace(owner, task.ID, initial.ID), "", 5)
	require(t, err)
	assertEqual(t, len(rows), 2)
	for _, row := range rows {
		if len(row.Value) > 1000 || bytes.Contains(row.Value, []byte("synthetic revision")) {
			t.Fatal("artifact body stored in metadata")
		}
	}
	events, err := db.Events(0, 10)
	require(t, err)
	assertEqual(t, len(events), 7)
	for index, want := range []struct {
		kind     string
		comment  CommentID
		artifact ArtifactID
		revision uint64
	}{
		{"comment.added", comment.ID, "", 0},
		{"comment.added", secondComment.ID, "", 0},
		{"artifact.created", "", initial.ID, 1},
		{"artifact.version_added", "", initial.ID, 2},
	} {
		event := events[index+2]
		assertEqual(t, event.Namespace, "tracking")
		assertEqual(t, event.ID, uint64(index+3))
		var payload AuditEvent
		require(t, json.Unmarshal(event.Data, &payload))
		assertEqual(t, payload.Kind, want.kind)
		assertEqual(t, payload.ProjectID, owner)
		assertEqual(t, payload.TaskID, task.ID)
		assertEqual(t, payload.CommentID, want.comment)
		assertEqual(t, payload.ArtifactID, want.artifact)
		assertEqual(t, payload.Revision, want.revision)
		assertEqual(t, payload.At, fixtureTime)
		for _, private := range []string{"synthetic revision", "Original evidence", "A newer comment", "reporter", "run-2"} {
			if bytes.Contains(event.Data, []byte(private)) {
				t.Fatalf("audit copied user content: %s", event.Data)
			}
		}
	}
}

func TestHistoryRejectsInvalidAndCrossTaskRequests(t *testing.T) {
	local, artifacts, db, task, data := historyFixture(t)
	owner := task.ProjectID
	otherProject := createProject(t, local, projectID(2))
	other := createTask(t, local, owner)
	draft := ArtifactDraft{Title: "Evidence"}
	good, err := artifacts.CreateArtifact(owner, task.ID, draft, strings.NewReader(""))
	require(t, err)
	assertEqual(t, len(readArtifact(t, artifacts, good)), 0)
	second, err := artifacts.CreateArtifact(owner, task.ID, draft, strings.NewReader("second artifact"))
	require(t, err)
	_, err = artifacts.AppendArtifact(owner, task.ID, good.ID, draft, strings.NewReader("second revision"))
	require(t, err)
	_, err = artifacts.AppendArtifact(owner, task.ID, second.ID, draft, strings.NewReader("second revision"))
	require(t, err)
	comment, err := local.AddComment(owner, task.ID, CommentDraft{Body: "first"})
	require(t, err)
	_, err = local.AddComment(owner, task.ID, CommentDraft{Body: "second"})
	require(t, err)

	before, err := db.Events(0, 30)
	require(t, err)
	entries, err := os.ReadDir(filepath.Join(data, "artifacts"))
	require(t, err)
	_, err = local.GetComment(owner, task.ID, CommentID("../escape"))
	assertError(t, err, ErrInvalid)
	_, err = local.GetComment(owner, other.ID, comment.ID)
	assertError(t, err, ErrNotFound)
	_, err = local.AddComment(otherProject.ID, task.ID, CommentDraft{Body: "misplaced"})
	assertError(t, err, ErrNotFound)
	_, err = local.ListComments(owner, taskID(77), PageRequest{})
	assertError(t, err, ErrNotFound)
	_, err = local.GetComment(owner, taskID(77), comment.ID)
	assertError(t, err, ErrNotFound)
	for _, draft := range []CommentDraft{
		{Body: "\n  "},
		{Body: "\xff"},
		{Body: "valid", Provenance: Provenance{Source: "made-up"}},
		{Body: "valid", Provenance: Provenance{Source: SourceHuman, Author: "\xff"}},
		{Body: "valid", Provenance: Provenance{Source: SourceHarness, Reference: "\xff"}},
	} {
		_, err = local.AddComment(owner, task.ID, draft)
		assertError(t, err, ErrInvalid)
	}
	_, err = artifacts.CreateArtifact(owner, task.ID, ArtifactDraft{Title: " "}, strings.NewReader("bad"))
	assertError(t, err, ErrInvalid)
	_, err = artifacts.CreateArtifact(owner, task.ID, draft, nil)
	assertError(t, err, ErrInvalid)
	_, err = artifacts.CreateArtifact(otherProject.ID, task.ID, draft, strings.NewReader("bad"))
	assertError(t, err, ErrNotFound)
	_, err = artifacts.AppendArtifact(owner, task.ID, good.ID, ArtifactDraft{Title: "\xff"}, strings.NewReader("bad"))
	assertError(t, err, ErrInvalid)
	_, err = artifacts.AppendArtifact(owner, other.ID, good.ID, draft, strings.NewReader("bad"))
	assertError(t, err, ErrNotFound)
	_, err = artifacts.GetArtifactVersion(owner, task.ID, good.ID, 0)
	assertError(t, err, ErrInvalid)
	_, err = artifacts.GetArtifactVersion(owner, task.ID, good.ID, 3)
	assertError(t, err, ErrNotFound)
	_, err = artifacts.GetArtifactVersion(owner, task.ID, ArtifactID("../escape"), 1)
	assertError(t, err, ErrInvalid)
	_, err = artifacts.GetArtifactVersion(otherProject.ID, task.ID, good.ID, 1)
	assertError(t, err, ErrNotFound)
	_, err = artifacts.ListArtifacts(otherProject.ID, task.ID, PageRequest{})
	assertError(t, err, ErrNotFound)
	_, err = artifacts.ListArtifactVersions(owner, other.ID, good.ID, PageRequest{})
	assertError(t, err, ErrNotFound)
	_, err = artifacts.OpenArtifactContent(owner, other.ID, good.ID, 1)
	assertError(t, err, ErrNotFound)

	comments, err := local.ListComments(owner, task.ID, PageRequest{Limit: 1})
	require(t, err)
	_, err = local.ListComments(owner, other.ID, PageRequest{Cursor: comments.NextCursor})
	assertError(t, err, ErrInvalid)
	heads, err := artifacts.ListArtifacts(owner, task.ID, PageRequest{Limit: 1})
	require(t, err)
	if len(heads.Items) != 1 || heads.NextCursor == "" {
		t.Fatalf("first artifact page: %+v", heads)
	}
	more, err := artifacts.ListArtifacts(owner, task.ID, PageRequest{Cursor: heads.NextCursor})
	require(t, err)
	if len(more.Items) != 1 || more.NextCursor != "" || heads.Items[0].ID >= more.Items[0].ID ||
		heads.Items[0].Version != 2 || more.Items[0].Version != 2 {
		t.Fatalf("unexpected artifact page: %+v, %+v", heads, more)
	}
	_, err = artifacts.ListArtifacts(owner, other.ID, PageRequest{Cursor: heads.NextCursor})
	assertError(t, err, ErrInvalid)
	versions, err := artifacts.ListArtifactVersions(owner, task.ID, good.ID, PageRequest{Limit: 1})
	require(t, err)
	_, err = artifacts.ListArtifactVersions(owner, task.ID, second.ID, PageRequest{Cursor: versions.NextCursor})
	assertError(t, err, ErrInvalid)
	_, err = artifacts.ListArtifactVersions(owner, task.ID, good.ID, PageRequest{Limit: MaxPageSize + 1})
	assertError(t, err, ErrInvalid)
	_, err = artifacts.ListArtifactVersions(owner, task.ID, good.ID, PageRequest{Cursor: strings.Split(versions.NextCursor, ":")[0] + ":xyz"})
	assertError(t, err, ErrInvalid)

	after, err := db.Events(0, 30)
	require(t, err)
	assertEqual(t, after, before)
	laterEntries, err := os.ReadDir(filepath.Join(data, "artifacts"))
	require(t, err)
	assertEqual(t, len(laterEntries), len(entries))
}

func TestConcurrentArtifactsKeepEveryVersion(t *testing.T) {
	local, artifacts, db, task, data := historyFixture(t)
	other, err := OpenArtifacts(local, data)
	require(t, err)
	owner := task.ProjectID
	seed, err := artifacts.CreateArtifact(owner, task.ID, ArtifactDraft{Title: "initial"}, strings.NewReader("zero"))
	require(t, err)
	const count = 24
	reached := make(chan struct{}, count)
	start := make(chan struct{})
	results := make(chan ArtifactVersion, count)
	failures := make(chan error, count)
	var workers sync.WaitGroup
	for i := range count {
		target := artifacts
		if i%2 == 0 {
			target = other
		}
		workers.Go(func() {
			name := fmt.Sprintf("candidate-%d", i)
			version, err := target.AppendArtifact(owner, task.ID, seed.ID, ArtifactDraft{Title: name}, &beforeRead{
				callback: func() {
					reached <- struct{}{}
					<-start
				},
				Reader: strings.NewReader(name),
			})
			results <- version
			failures <- err
		})
	}
	for range count {
		select {
		case <-reached:
		case premature := <-failures:
			close(start)
			t.Fatalf("append returned before reading content: %v", premature)
		case <-time.After(10 * time.Second):
			close(start)
			t.Fatal("append did not reach content reader")
		}
	}
	close(start)
	workers.Wait()
	close(failures)
	close(results)
	for failure := range failures {
		require(t, failure)
	}
	versions, err := artifacts.ListArtifactVersions(owner, task.ID, seed.ID, PageRequest{})
	require(t, err)
	assertEqual(t, len(versions.Items), count+1)
	assertEqual(t, versions.Items[0], seed)
	seen := make(map[string]bool)
	for result := range results {
		assertEqual(t, versions.Items[result.Version-1], result)
		assertEqual(t, string(readArtifact(t, artifacts, result)), result.Title)
		if seen[result.Title] {
			t.Fatalf("duplicate version %q", result.Title)
		}
		seen[result.Title] = true
	}
	events, err := db.Events(0, count+10)
	require(t, err)
	assertEqual(t, len(events), count+3)
	for index, event := range events[2:] {
		var audit AuditEvent
		require(t, json.Unmarshal(event.Data, &audit))
		assertEqual(t, audit.Revision, uint64(index+1))
		assertEqual(t, audit.ArtifactID, seed.ID)
	}
}

func TestHistoryFailureDoesNotPublishMetadata(t *testing.T) {
	local, artifacts, db, task, data := historyFixture(t)
	owner := task.ProjectID
	draft := ArtifactDraft{Title: "Synthetic evidence"}
	good, err := artifacts.CreateArtifact(owner, task.ID, draft, strings.NewReader("stable first version"))
	require(t, err)
	sourceFailure := errors.New("synthetic source failure")
	_, err = artifacts.AppendArtifact(owner, task.ID, good.ID, draft, io.MultiReader(strings.NewReader("partial"), failingReader{sourceFailure}))
	assertError(t, err, ErrArtifactContent)
	assertError(t, err, sourceFailure)
	items, err := os.ReadDir(filepath.Join(data, "artifacts"))
	require(t, err)
	assertEqual(t, len(items), 1)
	before, err := db.Events(0, 10)
	require(t, err)
	assertEqual(t, len(before), 3)

	local.now = func() time.Time { return time.Time{} }
	_, err = local.AddComment(owner, task.ID, CommentDraft{Body: "invalid clock"})
	assertError(t, err, ErrInvalid)
	_, err = artifacts.CreateArtifact(owner, task.ID, draft, strings.NewReader("invalid clock"))
	assertError(t, err, ErrInvalid)
	local.now = func() time.Time { return fixtureTime }
	_, err = artifacts.AppendArtifact(owner, task.ID, good.ID, draft, &beforeRead{
		callback: func() { require(t, db.Close()) },
		Reader:   strings.NewReader("durable orphan"),
	})
	assertError(t, err, store.ErrClosed)
	items, err = os.ReadDir(filepath.Join(data, "artifacts"))
	require(t, err)
	assertEqual(t, len(items), 2)

	db = openFixture(t, filepath.Join(data, "history.db"))
	artifacts, err = OpenArtifacts(NewLocal(db, func() time.Time { return fixtureTime }), data)
	require(t, err)
	latest, err := artifacts.ListArtifacts(owner, task.ID, PageRequest{})
	require(t, err)
	assertEqual(t, latest.Items, []ArtifactVersion{good})
	assertEqual(t, string(readArtifact(t, artifacts, good)), "stable first version")
	after, err := db.Events(0, 10)
	require(t, err)
	assertEqual(t, after, before)
}

type failingReader struct{ err error }

func (r failingReader) Read([]byte) (int, error) { return 0, r.err }

type beforeRead struct {
	once     sync.Once
	callback func()
	io.Reader
}

func (r *beforeRead) Read(data []byte) (int, error) {
	r.once.Do(r.callback)
	return r.Reader.Read(data)
}

func readArtifact(t *testing.T, artifacts *Artifacts, version ArtifactVersion) []byte {
	t.Helper()
	content, err := artifacts.OpenArtifactContent(version.ProjectID, version.TaskID, version.ID, version.Version)
	require(t, err)
	defer func() { require(t, content.Close()) }()
	data, err := io.ReadAll(content)
	require(t, err)
	return data
}

func TestArtifactDirectorySubstitutionDuringWrite(t *testing.T) {
	_, artifacts, db, task, data := historyFixture(t)
	storage := filepath.Join(data, "artifacts")
	moved := filepath.Join(data, "moved")
	outside := t.TempDir()
	draft := ArtifactDraft{Title: "Synthetic candidate"}
	_, err := artifacts.CreateArtifact(task.ProjectID, task.ID, draft, &beforeRead{
		callback: func() {
			require(t, os.Rename(storage, moved))
			require(t, os.Symlink(outside, storage))
		},
		Reader: strings.NewReader("unpublished"),
	})
	assertError(t, err, ErrUnsafeArtifact)
	events, err := db.Events(0, 10)
	require(t, err)
	assertEqual(t, len(events), 2)
	page, err := artifacts.ListArtifacts(task.ProjectID, task.ID, PageRequest{})
	require(t, err)
	assertEqual(t, len(page.Items), 0)
	files, err := os.ReadDir(outside)
	require(t, err)
	assertEqual(t, len(files), 0)
}
