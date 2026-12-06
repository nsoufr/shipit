package tracking

import (
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/store"
	"golang.org/x/sys/unix"
)

func TestArtifactDirectoryOwnershipAndPublicationCollision(t *testing.T) {
	local, artifacts, _, task, data := historyFixture(t)
	_, err := OpenArtifacts(nil, data)
	assertError(t, err, ErrInvalid)
	assertNoArtifactContentError(t, err)
	_, err = OpenArtifacts(local, "relative")
	assertError(t, err, ErrInvalid)
	assertNoArtifactContentError(t, err)
	_, err = OpenArtifacts(local, filepath.Join(data, "absent"))
	assertError(t, err, fs.ErrNotExist)
	assertError(t, err, ErrArtifactContent)
	_, err = ownedFile(-1, unix.S_IFDIR, 0077)
	assertError(t, err, unix.EBADF)

	unwritable := t.TempDir()
	require(t, os.Chmod(unwritable, 0500))
	_, err = OpenArtifacts(local, unwritable)
	require(t, os.Chmod(unwritable, 0700))
	assertError(t, err, fs.ErrPermission)
	assertError(t, err, ErrArtifactContent)
	entries, err := os.ReadDir(unwritable)
	require(t, err)
	assertEqual(t, len(entries), 0)
	_, err = OpenArtifacts(local, unwritable)
	require(t, err)

	unsafe := t.TempDir()
	require(t, os.Chmod(unsafe, 0770))
	_, err = OpenArtifacts(local, unsafe)
	assertError(t, err, ErrUnsafeArtifact)
	assertNoArtifactContentError(t, err)
	require(t, os.Chmod(unsafe, 0700))
	child := filepath.Join(unsafe, "artifacts")
	require(t, os.Mkdir(child, 0700))
	require(t, os.Chmod(child, 0750))
	_, err = OpenArtifacts(local, unsafe)
	assertError(t, err, ErrUnsafeArtifact)
	assertNoArtifactContentError(t, err)

	draft := ArtifactDraft{Title: "Collision fixture"}
	version, err := artifacts.CreateArtifact(task.ProjectID, task.ID, draft, strings.NewReader("stable"))
	require(t, err)
	record, err := artifacts.getVersion(task.ProjectID, task.ID, version.ID, version.Version)
	require(t, err)
	root := filepath.Join(data, "artifacts")
	path := filepath.Join(root, record.blobName())
	info, err := os.Stat(root)
	require(t, err)
	assertEqual(t, info.Mode().Perm(), fs.FileMode(0700))
	info, err = os.Stat(path)
	require(t, err)
	assertEqual(t, info.Mode().Perm(), fs.FileMode(0600))

	err = artifacts.writeContent(&record, strings.NewReader("attempted replacement"))
	assertError(t, err, fs.ErrExist)
	assertEqual(t, string(readArtifact(t, artifacts, version)), "stable")

	backup := filepath.Join(data, "moved-artifact")
	require(t, os.Rename(path, backup))
	require(t, os.Symlink(backup, path))
	err = artifacts.writeContent(&record, strings.NewReader("attempted replacement"))
	assertError(t, err, fs.ErrExist)
	original, err := os.ReadFile(backup)
	require(t, err)
	assertEqual(t, string(original), "stable")
	require(t, os.Rename(root, filepath.Join(data, "moved-dir")))
	_, err = artifacts.CreateArtifact(task.ProjectID, task.ID, draft, strings.NewReader("inaccessible directory"))
	assertError(t, err, fs.ErrNotExist)
	assertError(t, err, ErrArtifactContent)
	_, err = artifacts.OpenArtifactContent(task.ProjectID, task.ID, version.ID, 1)
	assertError(t, err, fs.ErrNotExist)
	assertError(t, err, ErrArtifactContent)
}

func TestArtifactRejectsMissingModifiedAndUnsafeFiles(t *testing.T) {
	_, artifacts, db, task, data := historyFixture(t)
	version, err := artifacts.CreateArtifact(task.ProjectID, task.ID, ArtifactDraft{Title: "Integrity fixture"}, strings.NewReader("stable"))
	require(t, err)
	record, err := artifacts.getVersion(task.ProjectID, task.ID, version.ID, version.Version)
	require(t, err)
	path := filepath.Join(data, "artifacts", record.blobName())
	backup := filepath.Join(data, "original-file")
	require(t, os.Rename(path, backup))
	open := func(wants ...error) {
		t.Helper()
		file, err := artifacts.OpenArtifactContent(task.ProjectID, task.ID, version.ID, 1)
		for _, want := range wants {
			if !errors.Is(err, want) {
				t.Errorf("got error %v, want %v", err, want)
			}
		}
		if file != nil {
			t.Fatal("returned a stream for invalid content")
		}
	}
	open(ErrArtifactContent, fs.ErrNotExist)
	require(t, os.WriteFile(path, []byte("changed length"), 0600))
	open(ErrArtifactContent)
	require(t, os.WriteFile(path, []byte("forged"), 0600))
	open(ErrArtifactContent)
	require(t, os.Chmod(path, 0644))
	open(ErrUnsafeArtifact)
	require(t, os.Chmod(path, 0200))
	open(ErrArtifactContent, fs.ErrPermission)
	metadata, err := artifacts.GetArtifactVersion(task.ProjectID, task.ID, version.ID, 1)
	require(t, err)
	assertEqual(t, metadata, version)
	require(t, os.Remove(path))
	require(t, os.Symlink(backup, path))
	open(ErrUnsafeArtifact)
	require(t, os.Remove(path))
	require(t, os.Link(backup, path))
	open(ErrUnsafeArtifact)
	require(t, os.Remove(path))
	require(t, unix.Mkfifo(path, 0600))
	open(ErrUnsafeArtifact)
	require(t, os.Remove(path))
	require(t, os.Rename(backup, path))
	assertEqual(t, string(readArtifact(t, artifacts, version)), "stable")
	events, err := db.Events(0, 8)
	require(t, err)
	assertEqual(t, len(events), 3)
}

func TestArtifactRejectsReplacedBlobDuringPublication(t *testing.T) {
	_, artifacts, db, task, data := historyFixture(t)
	dir := filepath.Join(data, "artifacts")
	_, err := artifacts.CreateArtifact(task.ProjectID, task.ID, ArtifactDraft{Title: "Replaced file"}, &beforeRead{
		callback: func() {
			files, err := os.ReadDir(dir)
			require(t, err)
			assertEqual(t, len(files), 1)
			name := filepath.Join(dir, files[0].Name())
			require(t, os.Rename(name, filepath.Join(data, "moved-file")))
			require(t, os.WriteFile(name, []byte("replacement"), 0600))
		},
		Reader: strings.NewReader("original"),
	})
	assertError(t, err, ErrUnsafeArtifact)
	events, err := db.Events(0, 8)
	require(t, err)
	assertEqual(t, len(events), 2)
}

func TestArtifactRejectsVanishedBlobDuringPublication(t *testing.T) {
	_, artifacts, db, task, data := historyFixture(t)
	dir := filepath.Join(data, artifactsDirectory)
	moved := filepath.Join(data, "moved-unpublished-file")
	version, err := artifacts.CreateArtifact(task.ProjectID, task.ID, ArtifactDraft{Title: "Vanished file"}, &beforeRead{
		callback: func() {
			files, err := os.ReadDir(dir)
			require(t, err)
			assertEqual(t, len(files), 1)
			require(t, os.Rename(filepath.Join(dir, files[0].Name()), moved))
		},
		Reader: strings.NewReader("original"),
	})
	assertError(t, err, ErrArtifactContent)
	assertError(t, err, fs.ErrNotExist)
	assertEqual(t, version, ArtifactVersion{})
	content, err := os.ReadFile(moved)
	require(t, err)
	assertEqual(t, string(content), "original")
	page, err := artifacts.ListArtifacts(task.ProjectID, task.ID, PageRequest{})
	require(t, err)
	assertEqual(t, len(page.Items), 0)
	events, err := db.Events(0, 8)
	require(t, err)
	assertEqual(t, len(events), 2)
}

func TestArtifactRejectsSizeChangeDuringWrite(t *testing.T) {
	_, artifacts, _, task, data := historyFixture(t)
	dir := filepath.Join(data, artifactsDirectory)
	version, err := artifacts.CreateArtifact(task.ProjectID, task.ID, ArtifactDraft{Title: "Changed file size"}, &beforeRead{
		callback: func() {
			files, err := os.ReadDir(dir)
			require(t, err)
			assertEqual(t, len(files), 1)
			require(t, os.Truncate(filepath.Join(dir, files[0].Name()), 100))
		},
		Reader: strings.NewReader("original"),
	})
	assertError(t, err, ErrArtifactContent)
	assertEqual(t, version, ArtifactVersion{})
	files, err := os.ReadDir(dir)
	require(t, err)
	assertEqual(t, len(files), 0)
	page, err := artifacts.ListArtifacts(task.ProjectID, task.ID, PageRequest{})
	require(t, err)
	assertEqual(t, len(page.Items), 0)
}

func TestArtifactVerificationRetainsFilesystemCause(t *testing.T) {
	path := filepath.Join(t.TempDir(), "blob")
	writeOnly, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0600)
	require(t, err)
	_, err = writeOnly.WriteString("extra")
	require(t, err)
	defer writeOnly.Close()

	record := artifactRecord{ArtifactVersion: ArtifactVersion{SHA256: emptyArtifactSHA256}}
	err = verifyArtifactContent(t.Context(), writeOnly, record)
	assertError(t, err, ErrArtifactContent)
	assertError(t, err, unix.EBADF)
	record.Size = 1
	err = verifyArtifactContent(t.Context(), writeOnly, record)
	assertError(t, err, ErrArtifactContent)
	assertError(t, err, unix.EBADF)

	file, err := os.Open(path)
	require(t, err)
	defer file.Close()
	record.Size = 0
	assertError(t, verifyArtifactContent(t.Context(), file, record), ErrArtifactContent)

	readPipe, writePipe, err := os.Pipe()
	require(t, err)
	defer readPipe.Close()
	require(t, writePipe.Close())
	err = verifyArtifactContent(t.Context(), readPipe, record)
	assertError(t, err, ErrArtifactContent)
	assertError(t, err, unix.ESPIPE)
}

func TestHistoryRejectsCorruptMetadata(t *testing.T) {
	local, artifacts, db, task, _ := historyFixture(t)
	owner := task.ProjectID
	comment, err := local.AddComment(owner, task.ID, CommentDraft{Body: "Comment"})
	require(t, err)
	commentNS := historyNamespace("comments", owner, task.ID)
	for _, invalid := range []string{`{"body":"invalid"}`, `{"id":"../escape","body":"invalid"}`} {
		overwriteHistory(t, db, commentNS, string(comment.ID), []byte(invalid))
		_, err := local.GetComment(owner, task.ID, comment.ID)
		assertError(t, err, store.ErrCorrupt)
		_, err = local.ListComments(owner, task.ID, PageRequest{})
		assertError(t, err, store.ErrCorrupt)
	}

	version, err := artifacts.CreateArtifact(owner, task.ID, ArtifactDraft{Title: "Metadata fixture"}, strings.NewReader("stable"))
	require(t, err)
	headNS := historyNamespace("artifacts", owner, task.ID)
	historyNS := artifactVersionNamespace(owner, task.ID, version.ID)
	key := versionKey(1)
	valid, err := db.Get(historyNS, key)
	require(t, err)
	for _, mutate := range []func(map[string]any){
		func(row map[string]any) { row["blob_id"] = "../escape" },
		func(row map[string]any) { row["project_id"] = projectID(2) },
		func(row map[string]any) { row["task_id"] = taskID(42) },
		func(row map[string]any) { row["id"] = taskID(42) },
		func(row map[string]any) { row["sha256"] = "invalid" },
		func(row map[string]any) { delete(row, "size") },
		func(row map[string]any) { row["size"] = -1 },
		func(row map[string]any) { row["size"] = 0 },
		func(row map[string]any) { row["version"] = 2 },
		func(row map[string]any) { row["provenance"] = nil },
		func(row map[string]any) { row["BLOB_ID"] = row["blob_id"] },
	} {
		var row map[string]any
		require(t, json.Unmarshal(valid, &row))
		mutate(row)
		value, err := json.Marshal(row)
		require(t, err)
		overwriteHistory(t, db, historyNS, key, value)
		_, err = artifacts.GetArtifactVersion(owner, task.ID, version.ID, 1)
		assertError(t, err, store.ErrCorrupt)
		_, err = artifacts.ListArtifactVersions(owner, task.ID, version.ID, PageRequest{})
		assertError(t, err, store.ErrCorrupt)
		_, err = artifacts.ListArtifacts(owner, task.ID, PageRequest{})
		assertError(t, err, store.ErrCorrupt)
	}
	overwriteHistory(t, db, historyNS, key, bytes.Replace(valid, []byte("{"), []byte(`{"blob_id":"../escape",`), 1))
	_, err = artifacts.OpenArtifactContent(owner, task.ID, version.ID, 1)
	assertError(t, err, store.ErrCorrupt)
	assertNoArtifactContentError(t, err)
	require(t, db.Write([]store.Change{{Namespace: historyNS, Key: key, Delete: true}}, []store.NewEvent{{Namespace: "fixture"}}))
	_, err = artifacts.GetArtifactVersion(owner, task.ID, version.ID, 1)
	assertError(t, err, store.ErrCorrupt)
	overwriteHistory(t, db, headNS, string(version.ID), []byte("bad"))
	_, err = artifacts.ListArtifacts(owner, task.ID, PageRequest{})
	assertError(t, err, store.ErrCorrupt)
	_, err = artifacts.GetArtifactVersion(owner, task.ID, version.ID, 1)
	assertError(t, err, store.ErrCorrupt)
}

func assertNoArtifactContentError(t *testing.T, err error) {
	t.Helper()
	if errors.Is(err, ErrArtifactContent) {
		t.Fatalf("unexpected artifact content error: %v", err)
	}
}

func TestArtifactVersionCannotOverwriteExistingNumber(t *testing.T) {
	_, artifacts, db, task, _ := historyFixture(t)
	owner := task.ProjectID
	draft := ArtifactDraft{Title: "Immutable"}
	version, err := artifacts.CreateArtifact(owner, task.ID, draft, strings.NewReader("stable"))
	require(t, err)
	record, err := artifacts.getVersion(owner, task.ID, version.ID, 1)
	require(t, err)
	record.Version = 2
	value, err := json.Marshal(record)
	require(t, err)
	ns := artifactVersionNamespace(owner, task.ID, version.ID)
	overwriteHistory(t, db, ns, versionKey(2), value)
	before, err := db.Events(0, 10)
	require(t, err)
	_, err = artifacts.AppendArtifact(owner, task.ID, version.ID, draft, strings.NewReader("cannot overwrite"))
	assertError(t, err, store.ErrCorrupt)
	persisted, err := db.Get(ns, versionKey(2))
	require(t, err)
	assertEqual(t, persisted, value)
	latest, err := artifacts.ListArtifacts(owner, task.ID, PageRequest{})
	require(t, err)
	assertEqual(t, latest.Items, []ArtifactVersion{version})
	after, err := db.Events(0, 10)
	require(t, err)
	assertEqual(t, after, before)

	record.Version = math.MaxUint64
	value, err = json.Marshal(record)
	require(t, err)
	overwriteHistory(t, db, ns, versionKey(record.Version), value)
	overwriteHistory(t, db, historyNamespace("artifacts", owner, task.ID), string(version.ID), []byte(versionKey(record.Version)))
	_, err = artifacts.AppendArtifact(owner, task.ID, version.ID, draft, strings.NewReader("cannot wrap around"))
	assertError(t, err, ErrConflict)
}

func TestArtifactUnencodableTimestampLeavesNoMetadata(t *testing.T) {
	local, artifacts, db, task, _ := historyFixture(t)
	local.now = func() time.Time { return time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC) }
	_, err := artifacts.CreateArtifact(task.ProjectID, task.ID, ArtifactDraft{Title: "Invalid time"}, strings.NewReader("unreferenced"))
	assertError(t, err, ErrInvalid)
	events, err := db.Events(0, 10)
	require(t, err)
	assertEqual(t, len(events), 2)
	items, err := artifacts.ListArtifacts(task.ProjectID, task.ID, PageRequest{})
	require(t, err)
	assertEqual(t, len(items.Items), 0)
}

func overwriteHistory(t *testing.T, db *store.Store, namespace, key string, value []byte) {
	t.Helper()
	require(t, db.Write([]store.Change{{Namespace: namespace, Key: key, Value: value}}, []store.NewEvent{{Namespace: "fixture"}}))
}

func TestArtifactPermissionsUnderRestrictiveUmask(t *testing.T) {
	_, artifacts, _, task, _ := historyFixture(t)
	previous := unix.Umask(0600)
	version, err := artifacts.CreateArtifact(task.ProjectID, task.ID, ArtifactDraft{Title: "Private file"}, strings.NewReader("readable by the owner"))
	unix.Umask(previous)
	require(t, err)
	assertEqual(t, string(readArtifact(t, artifacts, version)), "readable by the owner")
}
