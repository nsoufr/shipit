package tracking

import (
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/store"
)

func TestProjectChangesFilterCommittedEventsByProject(t *testing.T) {
	db := openFixture(t, filepath.Join(t.TempDir(), "changes.db"))
	l := NewLocal(db, func() time.Time { return fixtureTime })
	mine, other := projectID(1), projectID(2)
	empty := ChangeWait{ProjectID: mine}
	if !empty.Valid() || (ChangeWait{}).Valid() {
		t.Fatal("a change wait names exactly one valid project")
	}
	head, err := l.EventWatermark()
	require(t, err)
	if head != 0 {
		t.Fatalf("empty log watermark = %d", head)
	}
	_, err = l.CreateProject(mine, ProjectDraft{Name: "Mine"})
	require(t, err)
	created, err := l.EventWatermark()
	require(t, err)
	mark, err := l.ProjectChanges(mine, head)
	require(t, err)
	if mark != (ChangeMark{Watermark: created, Changed: true}) {
		t.Fatalf("own project event = %+v", mark)
	}
	// Another project's events and derived metric checkpoints move no
	// watermark the client has to reload for.
	_, err = l.CreateProject(other, ProjectDraft{Name: "Other"})
	require(t, err)
	require(t, db.Write(nil, []store.NewEvent{{Namespace: metricCheckpoint, Data: []byte(`{"project_id":"` + string(mine) + `"}`)}}))
	mark, err = l.ProjectChanges(mine, created)
	require(t, err)
	if mark.Changed || mark.Watermark != created+1 {
		t.Fatalf("other project change = %+v", mark)
	}
	if mark, err = l.ProjectChanges(other, created); err != nil || !mark.Changed {
		t.Fatalf("the other project missed its change: %+v %v", mark, err)
	}
	// Todoist sync events name their project in a capitalized field.
	require(t, db.Write(nil, []store.NewEvent{{Namespace: "todoist.sync", Data: []byte(`{"Project":"` + string(other) + `"}`)}}))
	mark, err = l.ProjectChanges(mine, created+1)
	require(t, err)
	if mark.Changed {
		t.Fatalf("another project's sync event = %+v", mark)
	}
	require(t, db.Write(nil, []store.NewEvent{{Namespace: "todoist.sync", Data: []byte(`{"Project":"` + string(mine) + `"}`)}}))
	if mark, err = l.ProjectChanges(mine, mark.Watermark); err != nil || !mark.Changed {
		t.Fatalf("own sync event = %+v %v", mark, err)
	}
	// An event Shipit cannot attribute to a project concerns every project.
	for _, data := range []string{`not json`, `{"kind":"global"}`, `{"project_id":null}`} {
		before, err := l.EventWatermark()
		require(t, err)
		require(t, db.Write(nil, []store.NewEvent{{Namespace: "unattributed", Data: []byte(data)}}))
		if mark, err = l.ProjectChanges(mine, before); err != nil || !mark.Changed {
			t.Fatalf("unattributed event %s = %+v %v", data, mark, err)
		}
	}
	// A watermark beyond the log belongs to another store, and a backlog
	// beyond the scan bound is reported rather than read.
	current, err := l.EventWatermark()
	require(t, err)
	if mark, err = l.ProjectChanges(mine, current+1); err != nil || mark != (ChangeMark{Watermark: current, Changed: true}) {
		t.Fatalf("watermark from another store = %+v %v", mark, err)
	}
	backlog := make([]store.NewEvent, changeScanLimit+1)
	for i := range backlog {
		backlog[i] = store.NewEvent{Namespace: "other", Data: fmt.Appendf(nil, `{"project_id":"%s"}`, other)}
	}
	require(t, db.Write(nil, backlog))
	if mark, err = l.ProjectChanges(mine, current); err != nil || !mark.Changed || mark.Watermark != current+changeScanLimit+1 {
		t.Fatalf("long backlog = %+v %v", mark, err)
	}
	if mark, err = l.ProjectChanges(mine, current+1); err != nil || mark.Changed {
		t.Fatalf("bounded backlog of another project = %+v %v", mark, err)
	}
	// Reads never append events.
	after, err := l.EventWatermark()
	require(t, err)
	if after != current+changeScanLimit+1 {
		t.Fatalf("change reads wrote events: %d", after)
	}
	select {
	case <-l.Committed():
		t.Fatal("no commit happened since the channel was taken")
	default:
	}
	committed := l.Committed()
	_, err = l.CreateTask(mine, NewTask{Title: "Wake", Priority: P1})
	require(t, err)
	<-committed
	require(t, db.Close())
	if _, err := l.ProjectChanges(mine, 0); err == nil {
		t.Fatal("closed store read succeeded")
	}
	if _, err := l.EventWatermark(); err == nil {
		t.Fatal("closed store watermark succeeded")
	}
}
