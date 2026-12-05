package storesmoke

import (
	"errors"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/contribyard/shipit/internal/store"
)

func TestProductionStoreSmoke(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "live.db")
	snapshot := filepath.Join(dir, "snapshot.db")
	open := func(path string) *store.Store {
		t.Helper()
		db, err := store.Open(path)
		check(t, err)
		t.Cleanup(func() { check(t, db.Close()) })
		return db
	}

	db := open(path)
	check(t, db.Write([]store.Change{{Namespace: "workflow", Key: "fixture", Value: []byte("queued")}},
		[]store.NewEvent{{Namespace: "workflow", Data: []byte("scheduled")}}))
	check(t, db.Backup(snapshot))
	err := db.Write([]store.Change{
		{Namespace: "workflow", Key: "fixture", Delete: true},
		{Namespace: "workflow"},
	}, []store.NewEvent{{Namespace: "workflow", Data: []byte("failed write")}})
	if !errors.Is(err, store.ErrInvalid) {
		t.Fatalf("write with an invalid record should roll back: %v", err)
	}
	check(t, db.Close())
	db = open(path)
	assertSnapshot(t, db)

	check(t, db.Write([]store.Change{{Namespace: "workflow", Key: "fixture", Value: []byte("running")}},
		[]store.NewEvent{{Namespace: "workflow", Data: []byte("started")}}))
	if err := store.Restore(path, snapshot); !errors.Is(err, store.ErrLocked) {
		t.Fatalf("restore over live owner: %v", err)
	}
	check(t, db.Close())
	check(t, store.Restore(path, snapshot))
	assertSnapshot(t, open(path))
	t.Log("production bbolt store committed records and events, rolled back an invalid write, reopened, and restored a private snapshot after close")
}

func assertSnapshot(t *testing.T, db *store.Store) {
	t.Helper()
	value, err := db.Get("workflow", "fixture")
	check(t, err)
	if string(value) != "queued" {
		t.Fatalf("record value = %q, want queued", value)
	}
	events, err := db.Events(0, 10)
	check(t, err)
	want := []store.Event{{ID: 1, Namespace: "workflow", Data: []byte("scheduled")}}
	if !reflect.DeepEqual(events, want) {
		t.Fatalf("events = %+v, want %+v", events, want)
	}
}

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
