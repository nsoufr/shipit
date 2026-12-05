package store

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	bolt "go.etcd.io/bbolt"
	bolterr "go.etcd.io/bbolt/errors"
)

func TestTransactionsPersistAndReturnIndependentCopies(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pipeline.db")
	db := openStore(t, path)
	value := []byte("shaping")
	payload := []byte("released")
	write(t, db, []Change{
		{Namespace: "plans", Key: "alpha", Value: value},
		{Namespace: "runs", Key: "alpha", Value: []byte("queued")},
		{Namespace: "runs", Key: "empty", Value: []byte{}},
	}, []NewEvent{{Namespace: "plans", Data: payload}, {Namespace: "runs", Data: []byte("enqueued")}})

	value[0], payload[0] = 'X', 'X'
	read := requireRecord(t, db, "plans", "alpha", "shaping")
	read[0] = 'Y'
	readEvents := requireEvents(t, db, 0, 3, Event{1, "plans", []byte("released")}, Event{2, "runs", []byte("enqueued")})
	readEvents[0].Data[0] = 'Z'
	requireRecord(t, db, "plans", "alpha", "shaping")
	requireRecord(t, db, "runs", "alpha", "queued")
	if empty := requireRecord(t, db, "runs", "empty", ""); empty == nil {
		t.Fatal("an existing zero-length record must differ from a missing record")
	}

	write(t, db, []Change{
		{Namespace: "plans", Key: "alpha", Delete: true},
		{Namespace: "runs", Key: "never existed", Delete: true},
		{Namespace: "unknown", Key: "never existed", Delete: true},
	}, []NewEvent{{Namespace: "plans", Data: []byte("deleted")}})
	must(t, db.Close())

	db = openStore(t, path)
	if value, err := db.Get("plans", "alpha"); err != nil || value != nil {
		t.Fatalf("deleted record = %q, %v", value, err)
	}
	if value, err := db.Get("missing", "other"); err != nil || value != nil {
		t.Fatalf("missing namespace = %q, %v", value, err)
	}
	requireRecord(t, db, "runs", "alpha", "queued")
	requireEvents(t, db, 0, 1, Event{1, "plans", []byte("released")})
	requireEvents(t, db, 1, 3, Event{2, "runs", []byte("enqueued")}, Event{3, "plans", []byte("deleted")})
	requireEvents(t, db, 3, 2)
	requireEvents(t, db, ^uint64(0), 1)
}

func TestFailedWritesRollBackChangesAndSequences(t *testing.T) {
	db := openStore(t, filepath.Join(t.TempDir(), "pipeline.db"))
	write(t, db, []Change{{Namespace: "plans", Key: "alpha", Value: []byte("old")}},
		[]NewEvent{{Namespace: "plans", Data: []byte("created")}})
	for _, tc := range []struct {
		name    string
		changes []Change
		events  []NewEvent
	}{
		{"missing event", []Change{{Namespace: "plans", Key: "alpha", Delete: true}}, nil},
		{"bad event", []Change{{Namespace: "plans", Key: "alpha", Delete: true}}, []NewEvent{{Namespace: "plans"}, {}}},
		{"bad record after delete", []Change{{Namespace: "plans", Key: "alpha", Delete: true}, {Namespace: "plans"}}, []NewEvent{{Namespace: "plans"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wantError(t, db.Write(tc.changes, tc.events), ErrInvalid)
			requireRecord(t, db, "plans", "alpha", "old")
			requireEvents(t, db, 0, 5, Event{1, "plans", []byte("created")})
		})
	}
	write(t, db, nil, []NewEvent{{Namespace: "plans", Data: []byte("recovery")}})
	requireEvents(t, db, 1, 5, Event{2, "plans", []byte("recovery")})
}

func TestSchemaUpgradePreservesDataAndContinuesSequence(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	fixture(t, path, 1, func(tx *bolt.Tx) {
		bucket, err := tx.Bucket([]byte("records")).CreateBucket([]byte("plans"))
		must(t, err)
		must(t, bucket.Put([]byte("alpha"), []byte("previous")))
		must(t, tx.Bucket([]byte("events")).Put(number(1), []byte("\x00\x05plansold")))
	})

	db := openStore(t, path)
	requireRecord(t, db, "plans", "alpha", "previous")
	requireEvents(t, db, 0, 10, Event{1, "plans", []byte("old")})
	write(t, db, nil, []NewEvent{{Namespace: "plans", Data: []byte("new")}})
	must(t, db.Close())
	withBolt(t, path, true, func(tx *bolt.Tx) {
		if version := tx.Bucket([]byte("meta")).Get([]byte("version")); !bytes.Equal(version, number(2)) {
			t.Fatalf("stored schema version = %x", version)
		}
		if seq := tx.Bucket([]byte("events")).Sequence(); seq != 2 {
			t.Fatalf("stored event sequence = %d", seq)
		}
	})
}

func TestInvalidDatabasesAreNeverInitialized(t *testing.T) {
	for _, tc := range []struct {
		name   string
		setup  func(*testing.T, string)
		wanted error
	}{
		{"empty", func(t *testing.T, path string) { must(t, os.WriteFile(path, nil, 0600)) }, ErrCorrupt},
		{"not a database", func(t *testing.T, path string) { must(t, os.WriteFile(path, []byte("do-not-print-this"), 0600)) }, ErrCorrupt},
		{"unrelated bbolt database", func(t *testing.T, path string) {
			withBolt(t, path, false, func(tx *bolt.Tx) { _, err := tx.CreateBucket([]byte("unrelated")); must(t, err) })
		}, ErrCorrupt},
		{"uninitialized bbolt database", func(t *testing.T, path string) {
			withBolt(t, path, false, func(tx *bolt.Tx) {})
		}, ErrCorrupt},
		{"future", func(t *testing.T, path string) { fixture(t, path, 99, nil) }, ErrVersion},
		{"zero", func(t *testing.T, path string) { fixture(t, path, 0, nil) }, ErrCorrupt},
		{"malformed version", func(t *testing.T, path string) {
			fixture(t, path, 1, func(tx *bolt.Tx) {
				must(t, tx.Bucket([]byte("meta")).Put([]byte("version"), []byte("do-not-print-this")))
			})
		}, ErrCorrupt},
		{"legacy missing records", func(t *testing.T, path string) {
			fixture(t, path, 1, func(tx *bolt.Tx) { must(t, tx.DeleteBucket([]byte("records"))) })
		}, ErrCorrupt},
		{"legacy corrupt event", func(t *testing.T, path string) {
			fixture(t, path, 1, func(tx *bolt.Tx) {
				must(t, tx.Bucket([]byte("events")).Put(number(1), []byte("do-not-print-this")))
			})
		}, ErrCorrupt},
		{"legacy non-bucket namespace", func(t *testing.T, path string) {
			fixture(t, path, 1, func(tx *bolt.Tx) {
				must(t, tx.Bucket([]byte("records")).Put([]byte("namespace"), []byte("wrong shape")))
			})
		}, ErrCorrupt},
		{"legacy nested record bucket", func(t *testing.T, path string) {
			fixture(t, path, 1, func(tx *bolt.Tx) {
				ns, err := tx.Bucket([]byte("records")).CreateBucket([]byte("namespace"))
				must(t, err)
				_, err = ns.CreateBucket([]byte("wrong shape"))
				must(t, err)
			})
		}, ErrCorrupt},
		{"gap in legacy events", func(t *testing.T, path string) {
			fixture(t, path, 1, func(tx *bolt.Tx) {
				must(t, tx.Bucket([]byte("events")).Put(number(2), []byte("\x00\x05plansold")))
			})
		}, ErrCorrupt},
		{"sequence disagrees with log", func(t *testing.T, path string) {
			fixture(t, path, 2, func(tx *bolt.Tx) { must(t, tx.Bucket([]byte("events")).SetSequence(99)) })
		}, ErrCorrupt},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "do-not-print-this.db")
			tc.setup(t, path)
			before := readFile(t, path)
			_, err := Open(path)
			wantError(t, err, tc.wanted)
			if strings.Contains(err.Error(), "do-not-print-this") {
				t.Fatalf("open exposed private information: %v", err)
			}
			if !bytes.Equal(readFile(t, path), before) {
				t.Fatal("failed open changed database bytes")
			}
			_, err = Open(path)
			wantError(t, err, tc.wanted)
		})
	}
}

func TestDatabaseIntegrityCheckPreservesCorruptFiles(t *testing.T) {
	path := filepath.Join(t.TempDir(), "corrupt.db")
	fixture(t, path, 2, nil)
	raw, err := bolt.Open(path, 0600, &bolt.Options{ReadOnly: true, PreLoadFreelist: true})
	must(t, err)
	pageSize := raw.Info().PageSize
	var offset int64
	must(t, raw.View(func(tx *bolt.Tx) error {
		for pageID := 2; int64(pageID*pageSize) < tx.Size(); pageID++ {
			page, err := tx.Page(pageID)
			must(t, err)
			if page.Type == "leaf" {
				offset = int64(pageID*pageSize + 8) // page type flags
				break
			}
		}
		return nil
	}))
	must(t, raw.Close())
	if offset == 0 {
		t.Fatal("fixture has no leaf page to corrupt")
	}
	file, err := os.OpenFile(path, os.O_RDWR, 0600)
	must(t, err)
	_, err = file.WriteAt([]byte{0, 0}, offset)
	must(t, err)
	must(t, file.Close())

	before := readFile(t, path)
	_, err = Open(path)
	wantError(t, err, ErrCorrupt)
	wantError(t, Restore(filepath.Join(filepath.Dir(path), "absent.db"), path), ErrCorrupt)
	if !bytes.Equal(readFile(t, path), before) {
		t.Fatal("integrity check changed the corrupt file")
	}
}

func TestUnsupportedTransactionModesAndSequenceExhaustion(t *testing.T) {
	path := filepath.Join(t.TempDir(), "live.db")
	db := openStore(t, path)
	must(t, db.db.View(func(tx *bolt.Tx) error {
		records, log := tx.Bucket([]byte("records")), tx.Bucket([]byte("events"))
		wantError(t, initializeSchema(tx), bolterr.ErrTxNotWritable)
		wantError(t, applyChange(records, Change{Namespace: "runs", Key: "job"}), bolterr.ErrTxNotWritable)
		wantError(t, appendEvent(log, NewEvent{Namespace: "runs"}), bolterr.ErrTxNotWritable)
		return nil
	}))
	write(t, db, []Change{{Namespace: "runs", Key: "job", Value: []byte("retained")}},
		[]NewEvent{{Namespace: "runs", Data: []byte("original")}})
	defer func() {
		must(t, db.db.Update(func(tx *bolt.Tx) error {
			return tx.Bucket([]byte("events")).SetSequence(1)
		}))
	}()
	must(t, db.db.Update(func(tx *bolt.Tx) error {
		return tx.Bucket([]byte("events")).SetSequence(^uint64(0))
	}))
	wantError(t, db.Write([]Change{{Namespace: "runs", Key: "job", Delete: true}},
		[]NewEvent{{Namespace: "runs", Data: []byte("exhausted")}}), ErrInvalid)
	requireRecord(t, db, "runs", "job", "retained")
	requireEvents(t, db, 0, 2, Event{1, "runs", []byte("original")})

	write(t, db, nil, nil)
}

func TestRestoreLocksAndPreservesDestinationOnFailure(t *testing.T) {
	dir := t.TempDir()
	path, backup := filepath.Join(dir, "initial.db"), filepath.Join(dir, "snapshot.db")
	db := openStore(t, path)
	write(t, db, []Change{{Namespace: "runs", Key: "x", Value: []byte("before")}},
		[]NewEvent{{Namespace: "runs", Data: []byte("before")}})
	must(t, db.Backup(backup))
	wantError(t, db.Backup(backup), fs.ErrExist)
	wantError(t, db.Backup(path), fs.ErrExist)

	alias := filepath.Join(t.TempDir(), "alias")
	must(t, os.Symlink(dir, alias))
	_, err := Open(filepath.Join(alias, "initial.db"))
	wantError(t, err, ErrLocked)
	wantError(t, Restore(filepath.Join(alias, "initial.db"), backup), ErrLocked)

	write(t, db, []Change{{Namespace: "runs", Key: "x", Value: []byte("after")}},
		[]NewEvent{{Namespace: "runs", Data: []byte("after")}})
	must(t, db.Close())

	before := readFile(t, path)
	future := filepath.Join(dir, "future.db")
	fixture(t, future, 99, nil)
	bad := filepath.Join(dir, "bad.db")
	must(t, os.WriteFile(bad, []byte("broken snapshot"), 0600))
	wantError(t, Restore(path, future), ErrVersion)
	wantError(t, Restore(path, bad), ErrCorrupt)
	wantError(t, Restore(path, filepath.Join(dir, "missing.db")), fs.ErrNotExist)
	if !bytes.Equal(readFile(t, path), before) {
		t.Fatal("failed restore changed the destination")
	}
	if _, err := os.Stat(filepath.Join(dir, "restored.db")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("unexpected destination before restore: %v", err)
	}
	must(t, Restore(path, backup))
	must(t, Restore(filepath.Join(dir, "restored.db"), backup))
	for _, file := range []string{path, backup, filepath.Join(dir, "restored.db"), path + ".lock"} {
		info, err := os.Stat(file)
		must(t, err)
		if info.Mode().Perm() != 0600 {
			t.Fatalf("permissions = %o for %s", info.Mode().Perm(), file)
		}
	}
	db = openStore(t, path)
	requireRecord(t, db, "runs", "x", "before")
	requireEvents(t, db, 0, 5, Event{1, "runs", []byte("before")})
}

func TestConcurrentBackupsObserveOneTransaction(t *testing.T) {
	dir := t.TempDir()
	db := openStore(t, filepath.Join(dir, "live.db"))
	var group sync.WaitGroup
	start := make(chan struct{})
	group.Go(func() {
		<-start
		for i := 1; i <= 30; i++ {
			value := fmt.Appendf(nil, "%d", i)
			err := db.Write([]Change{{Namespace: "runs", Key: "job", Value: value}}, []NewEvent{{Namespace: "runs", Data: value}})
			if err != nil {
				t.Error(err)
				return
			}
		}
	})
	t.Cleanup(group.Wait)
	close(start)
	for i := 0; i < 8; i++ {
		file := filepath.Join(dir, fmt.Sprintf("snapshot-%d.db", i))
		must(t, db.Backup(file))
		snapshot := openStore(t, file)
		events, err := snapshot.Events(0, 50)
		must(t, err)
		value, err := snapshot.Get("runs", "job")
		must(t, err)
		if len(events) == 0 {
			if value != nil {
				t.Fatalf("snapshot saved record %q without its event", value)
			}
		} else if last := events[len(events)-1]; last.ID != uint64(len(events)) || !bytes.Equal(last.Data, value) {
			t.Fatalf("inconsistent snapshot record %q, last event %+v", value, last)
		}
		must(t, snapshot.Close())
	}
	group.Wait()
	requireRecord(t, db, "runs", "job", "30")
}

func TestClosedStoreAndInvalidInput(t *testing.T) {
	dir := t.TempDir()
	db := openStore(t, filepath.Join(dir, "live.db"))
	_, err := db.Get("", "key")
	wantError(t, err, ErrInvalid)
	_, err = db.Events(0, 0)
	wantError(t, err, ErrInvalid)
	must(t, db.Close())
	must(t, db.Close())
	_, err = db.Get("runs", "job")
	wantError(t, err, ErrClosed)
	_, err = db.Events(0, 1)
	wantError(t, err, ErrClosed)
	wantError(t, db.Write(nil, []NewEvent{{Namespace: "runs"}}), ErrClosed)
	file := filepath.Join(dir, "closed-backup.db")
	wantError(t, db.Backup(file), ErrClosed)
	if _, err := os.Stat(file); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("failed backup exposed a file: %v", err)
	}
}

func openStore(t *testing.T, path string) *Store {
	t.Helper()
	db, err := Open(path)
	must(t, err)
	t.Cleanup(func() { must(t, db.Close()) })
	return db
}

func write(t *testing.T, db *Store, changes []Change, events []NewEvent) {
	t.Helper()
	must(t, db.Write(changes, events))
}

func requireRecord(t *testing.T, db *Store, namespace, key, expected string) []byte {
	t.Helper()
	value, err := db.Get(namespace, key)
	must(t, err)
	if value == nil || string(value) != expected {
		t.Fatalf("record %s/%s = %q, want %q", namespace, key, value, expected)
	}
	return value
}

func requireEvents(t *testing.T, db *Store, after uint64, limit int, expected ...Event) []Event {
	t.Helper()
	events, err := db.Events(after, limit)
	must(t, err)
	if !reflect.DeepEqual(events, expected) {
		t.Fatalf("events after %d limited to %d = %+v, want %+v", after, limit, events, expected)
	}
	return events
}

func fixture(t *testing.T, path string, version uint64, edit func(*bolt.Tx)) {
	t.Helper()
	withBolt(t, path, false, func(tx *bolt.Tx) {
		meta, err := tx.CreateBucket([]byte("meta"))
		must(t, err)
		must(t, meta.Put([]byte("version"), number(version)))
		_, err = tx.CreateBucket([]byte("records"))
		must(t, err)
		_, err = tx.CreateBucket([]byte("events"))
		must(t, err)
		if edit != nil {
			edit(tx)
		}
	})
}

func withBolt(t *testing.T, path string, readOnly bool, f func(*bolt.Tx)) {
	t.Helper()
	db, err := bolt.Open(path, 0600, &bolt.Options{ReadOnly: readOnly})
	must(t, err)
	defer func() { must(t, db.Close()) }()
	run := db.Update
	if readOnly {
		run = db.View
	}
	must(t, run(func(tx *bolt.Tx) error { f(tx); return nil }))
}

func number(value uint64) []byte {
	return binary.BigEndian.AppendUint64(nil, value)
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	must(t, err)
	return data
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func wantError(t *testing.T, err, wanted error) {
	t.Helper()
	if !errors.Is(err, wanted) {
		t.Fatalf("error = %v, want %v", err, wanted)
	}
}
