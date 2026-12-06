package tracking

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/contribyard/shipit/internal/store"
	"golang.org/x/sys/unix"
)

func TestArtifactFirstOpenWithRestrictiveUmask(t *testing.T) {
	local, _, _, task, _ := historyFixture(t)
	for _, test := range []struct {
		name string
		mask int
	}{
		{"no owner write", 0200},
		{"no owner permissions", 0700},
	} {
		t.Run(test.name, func(t *testing.T) {
			data := t.TempDir()
			var artifacts *Artifacts
			var openErr error
			func() {
				previous := unix.Umask(test.mask)
				defer unix.Umask(previous)
				artifacts, openErr = OpenArtifacts(local, data)
			}()
			child := filepath.Join(data, "artifacts")
			t.Cleanup(func() { require(t, os.Chmod(child, 0700)) })
			require(t, openErr)
			info, err := os.Stat(child)
			require(t, err)
			assertEqual(t, info.Mode().Perm(), fs.FileMode(0700))
			draft := ArtifactDraft{Title: "Stored under the initial directory"}
			_, err = artifacts.CreateArtifact(task.ProjectID, task.ID, draft, strings.NewReader("first write"))
			require(t, err)
			reopened, err := OpenArtifacts(local, data)
			require(t, err)
			_, err = reopened.CreateArtifact(task.ProjectID, task.ID, draft, strings.NewReader("second write"))
			require(t, err)
		})
	}
}

func TestArtifactOpenRejectsPreexistingUnwritableDirectory(t *testing.T) {
	local, _, _, _, _ := historyFixture(t)
	data := t.TempDir()
	child := filepath.Join(data, "artifacts")
	require(t, os.Mkdir(child, 0500))
	t.Cleanup(func() { require(t, os.Chmod(child, 0700)) })
	_, err := OpenArtifacts(local, data)
	assertError(t, err, ErrUnsafeArtifact)
	info, err := os.Stat(child)
	require(t, err)
	assertEqual(t, info.Mode().Perm(), fs.FileMode(0500))
}

func TestArtifactVersionPagesFollowCommittedHead(t *testing.T) {
	for _, test := range []struct {
		name string
		lost uint64
	}{
		{"uncommitted tail", 0},
		{"missing middle", 3},
		{"missing tail", 4},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, artifacts, db, task, _ := historyFixture(t)
			owner := task.ProjectID
			draft := ArtifactDraft{Title: "Synthetic evidence"}
			first, err := artifacts.CreateArtifact(owner, task.ID, draft, strings.NewReader("one"))
			require(t, err)
			second, err := artifacts.AppendArtifact(owner, task.ID, first.ID, draft, strings.NewReader("two"))
			require(t, err)
			_, err = artifacts.AppendArtifact(owner, task.ID, first.ID, draft, strings.NewReader("three"))
			require(t, err)
			_, err = artifacts.AppendArtifact(owner, task.ID, first.ID, draft, strings.NewReader("four"))
			require(t, err)
			namespace := artifactVersionNamespace(owner, task.ID, first.ID)
			if test.lost == 0 {
				overwriteHistory(t, db, historyNamespace("artifacts", owner, task.ID), string(first.ID), []byte(versionKey(second.Version)))
			} else {
				require(t, db.Write([]store.Change{{Namespace: namespace, Key: versionKey(test.lost), Delete: true}}, []store.NewEvent{{Namespace: "fixture"}}))
			}
			page, err := artifacts.ListArtifactVersions(owner, task.ID, first.ID, PageRequest{Limit: 2})
			require(t, err)
			assertEqual(t, page.Items, []ArtifactVersion{first, second})
			if test.lost == 0 {
				assertEqual(t, page.NextCursor, "")
				_, err = artifacts.GetArtifactVersion(owner, task.ID, first.ID, 3)
				assertError(t, err, ErrNotFound)
				last, err := artifacts.ListArtifactVersions(owner, task.ID, first.ID, PageRequest{Cursor: namespace + ":" + versionKey(second.Version)})
				require(t, err)
				assertEqual(t, last, Page[ArtifactVersion]{Items: []ArtifactVersion{}})
				return
			}
			assertEqual(t, page.NextCursor, namespace+":"+versionKey(second.Version))
			_, err = artifacts.ListArtifactVersions(owner, task.ID, first.ID, PageRequest{Cursor: page.NextCursor})
			assertError(t, err, store.ErrCorrupt)
			if test.lost == 3 {
				_, err = artifacts.ListArtifactVersions(owner, task.ID, first.ID, PageRequest{Cursor: page.NextCursor, Limit: 1})
				assertError(t, err, store.ErrCorrupt)
			}
		})
	}
}

func TestArtifactVersionPageDuringConcurrentAppend(t *testing.T) {
	_, artifacts, db, task, _ := historyFixture(t)
	owner := task.ProjectID
	draft := ArtifactDraft{Title: "Synthetic evidence"}
	first, err := artifacts.CreateArtifact(owner, task.ID, draft, strings.NewReader("one"))
	require(t, err)
	second, err := artifacts.AppendArtifact(owner, task.ID, first.ID, draft, strings.NewReader("two"))
	require(t, err)
	observedHead, err := artifacts.readHead(owner, task.ID, first.ID)
	require(t, err)
	third, err := artifacts.AppendArtifact(owner, task.ID, first.ID, draft, strings.NewReader("three"))
	require(t, err)

	namespace := artifactVersionNamespace(owner, task.ID, first.ID)
	request := PageRequest{Cursor: namespace + ":" + versionKey(first.Version), Limit: 1}
	page, err := artifacts.listCommittedVersions(namespace, observedHead, request)
	require(t, err)
	assertEqual(t, page, Page[ArtifactVersion]{Items: []ArtifactVersion{second}})
	current, err := artifacts.ListArtifactVersions(owner, task.ID, first.ID, request)
	require(t, err)
	assertEqual(t, current.Items, []ArtifactVersion{second})
	later, err := artifacts.ListArtifactVersions(owner, task.ID, first.ID, PageRequest{Cursor: current.NextCursor})
	require(t, err)
	assertEqual(t, later, Page[ArtifactVersion]{Items: []ArtifactVersion{third}})

	require(t, db.Close())
	_, err = artifacts.listCommittedVersions(namespace, observedHead, request)
	assertError(t, err, store.ErrClosed)
}

func TestArtifactBlobAllocationFailureKeepsHistory(t *testing.T) {
	_, artifacts, db, task, data := historyFixture(t)
	draft := ArtifactDraft{Title: "Artifact"}
	first, err := artifacts.CreateArtifact(task.ProjectID, task.ID, draft, strings.NewReader("original"))
	require(t, err)

	dir := filepath.Join(data, "artifacts")
	require(t, os.Chmod(dir, 0500))
	const content = "new version"
	body := strings.NewReader(content)
	failed, err := artifacts.AppendArtifact(task.ProjectID, task.ID, first.ID, draft, body)
	require(t, os.Chmod(dir, 0700))
	assertError(t, err, fs.ErrPermission)
	assertEqual(t, body.Len(), len(content))
	assertEqual(t, failed, ArtifactVersion{})
	page, listErr := artifacts.ListArtifactVersions(task.ProjectID, task.ID, first.ID, PageRequest{})
	require(t, listErr)
	assertEqual(t, page, Page[ArtifactVersion]{Items: []ArtifactVersion{first}})
	assertEqual(t, string(readArtifact(t, artifacts, first)), "original")
	events, eventsErr := db.Events(0, 8)
	require(t, eventsErr)
	assertEqual(t, len(events), 3)

	second, appendErr := artifacts.AppendArtifact(task.ProjectID, task.ID, first.ID, draft, body)
	require(t, appendErr)
	assertEqual(t, second.Version, first.Version+1)
	assertEqual(t, string(readArtifact(t, artifacts, second)), content)
	assertError(t, err, ErrArtifactContent)
}

func TestArtifactFailedWriteKeepsReplacementAtBlobName(t *testing.T) {
	_, artifacts, db, task, data := historyFixture(t)
	dir := filepath.Join(data, "artifacts")
	var path string
	_, err := artifacts.CreateArtifact(task.ProjectID, task.ID, ArtifactDraft{Title: "Failed write with replaced path"}, &beforeRead{
		callback: func() {
			files, err := os.ReadDir(dir)
			require(t, err)
			assertEqual(t, len(files), 1)
			path = filepath.Join(dir, files[0].Name())
			require(t, os.Rename(path, filepath.Join(data, "moved-file")))
			require(t, os.WriteFile(path, []byte("replacement"), 0600))
		},
		Reader: failingReader{errors.New("synthetic source failure")},
	})
	assertError(t, err, ErrArtifactContent)
	contents, err := os.ReadFile(path)
	require(t, err)
	assertEqual(t, string(contents), "replacement")
	page, err := artifacts.ListArtifacts(task.ProjectID, task.ID, PageRequest{})
	require(t, err)
	assertEqual(t, len(page.Items), 0)
	events, err := db.Events(0, 8)
	require(t, err)
	assertEqual(t, len(events), 2)
}
