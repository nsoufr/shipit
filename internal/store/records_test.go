package store

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
)

func TestScanBoundsSeeksAndCopies(t *testing.T) {
	db := openStore(t, filepath.Join(t.TempDir(), "records.db"))
	write(t, db, []Change{
		{Namespace: "fixture", Key: "b", Value: []byte("two")},
		{Namespace: "fixture", Key: "a", Value: []byte("one")},
		{Namespace: "fixture", Key: "d", Value: []byte("four")},
		{Namespace: "other", Key: "c", Value: []byte("different namespace")},
	}, []NewEvent{{Namespace: "fixture"}})
	check := func(namespace, after string, limit int, want []Record) []Record {
		t.Helper()
		got, err := db.Scan(namespace, after, limit)
		must(t, err)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("scan %q after %q limit %d = %v, want %v", namespace, after, limit, got, want)
		}
		return got
	}
	got := check("fixture", "", 2, []Record{{"a", []byte("one")}, {"b", []byte("two")}})
	got[0].Value[0] = 'X'
	check("fixture", "", 1, []Record{{"a", []byte("one")}})
	check("fixture", "a", 1, []Record{{"b", []byte("two")}})
	check("fixture", "c", 7, []Record{{"d", []byte("four")}})
	check("fixture", "d", 7, nil)
	check("fixture", "z", 7, nil)
	check("missing", "", 1, nil)
	_, err := db.Scan("", "", 1)
	wantError(t, err, ErrInvalid)
	_, err = db.Scan("fixture", "", 0)
	wantError(t, err, ErrInvalid)
	_, err = db.Scan("fixture", strings.Repeat("x", 40000), 2)
	wantError(t, err, ErrInvalid)
	must(t, db.Close())
	_, err = db.Scan("fixture", "", 1)
	wantError(t, err, ErrClosed)
}

func TestWriteIfRequiresMatchingStateAndCommitsOrRollsBack(t *testing.T) {
	db := openStore(t, filepath.Join(t.TempDir(), "records.db"))
	write(t, db, []Change{
		{Namespace: "fixture", Key: "a", Value: []byte("old")},
		{Namespace: "fixture", Key: "empty", Value: []byte{}},
	}, []NewEvent{{Namespace: "fixture", Data: []byte("first")}})
	change := []Change{{Namespace: "fixture", Key: "a", Value: []byte("new")}}
	event := []NewEvent{{Namespace: "fixture", Data: []byte("second")}}

	wantError(t, db.WriteIf([]Condition{{Namespace: "fixture", Key: "a", Expected: []byte("wrong")}}, change, event), ErrConflict)
	wantError(t, db.WriteIf([]Condition{{Namespace: "fixture", Key: "empty", Expected: nil}}, change, event), ErrConflict)
	wantError(t, db.WriteIf([]Condition{{Namespace: "fixture", Key: "absent", Expected: []byte{}}}, change, event), ErrConflict)
	wantError(t, db.WriteIf([]Condition{{Namespace: "new", Key: "missing", Expected: []byte("wrong")}}, change, event), ErrConflict)
	wantError(t, db.WriteIf([]Condition{{Namespace: "fixture"}}, change, event), ErrInvalid)
	wantError(t, db.WriteIf(nil, change, nil), ErrInvalid)
	valid := []Condition{
		{Namespace: "new", Key: "missing"},
		{Namespace: "fixture", Key: "a", Expected: []byte("old")},
		{Namespace: "fixture", Key: "empty", Expected: []byte{}},
	}
	wantError(t, db.WriteIf(valid, []Change{change[0], {}}, event), ErrInvalid)
	requireRecord(t, db, "fixture", "a", "old")
	requireEvents(t, db, 0, 10, Event{1, "fixture", []byte("first")})
	must(t, db.WriteIf(valid, change, event))
	requireRecord(t, db, "fixture", "a", "new")
	requireEvents(t, db, 0, 10, Event{1, "fixture", []byte("first")}, Event{2, "fixture", []byte("second")})
}

func TestRecordViewCopiesAndValidatesInputs(t *testing.T) {
	db := openStore(t, filepath.Join(t.TempDir(), "record-view.db"))
	write(t, db, []Change{{Namespace: "fixture", Key: "a", Value: []byte("one")}}, []NewEvent{{Namespace: "fixture"}})
	var viewValue []byte
	err := db.ReadRecords(func(view RecordView) error {
		_, err := view.Get("fixture", "")
		wantError(t, err, ErrInvalid)
		_, err = view.Scan("fixture", "", 0)
		wantError(t, err, ErrInvalid)
		viewValue, err = view.Get("fixture", "a")
		must(t, err)
		rows, err := view.Scan("fixture", "", 1)
		must(t, err)
		if len(rows) != 1 || string(rows[0].Value) != "one" {
			t.Fatalf("unexpected view rows: %+v", rows)
		}
		rows[0].Value[0] = 'x'
		if string(viewValue) != "one" {
			t.Fatalf("view results share storage: %q", viewValue)
		}
		return ErrConflict
	})
	wantError(t, err, ErrConflict)
	viewValue[0] = 'y'
	requireRecord(t, db, "fixture", "a", "one")
}

func TestWriteFromViewUsesTheWriterSnapshotAndRollsBack(t *testing.T) {
	db := openStore(t, filepath.Join(t.TempDir(), "writer-view.db"))
	const ns = "intake"
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			err := db.WriteFromView(func(view RecordView) ([]Change, []NewEvent, error) {
				data, err := view.Get(ns, "pull")
				if err != nil || data != nil {
					return nil, nil, err
				}
				return []Change{{Namespace: ns, Key: "pull", Value: []byte("one task")}},
					[]NewEvent{{Namespace: ns, Data: []byte("created")}}, nil
			})
			must(t, err)
		})
	}
	wg.Wait()
	requireRecord(t, db, ns, "pull", "one task")
	custom := errors.New("rejected")
	wantError(t, db.WriteFromView(func(RecordView) ([]Change, []NewEvent, error) {
		return nil, nil, custom
	}), custom)
	wantError(t, db.WriteFromView(func(RecordView) ([]Change, []NewEvent, error) {
		return []Change{{Namespace: ns, Key: "pull", Delete: true}}, nil, nil
	}), ErrInvalid)
	wantError(t, db.WriteFromView(func(RecordView) ([]Change, []NewEvent, error) {
		return []Change{{Namespace: ns, Key: "pull", Delete: true}, {}}, []NewEvent{{Namespace: ns}}, nil
	}), ErrInvalid)
	requireRecord(t, db, ns, "pull", "one task")
	requireEvents(t, db, 0, 10, Event{1, ns, []byte("created")})
}

func TestMetricsEventHeadIgnoresDerivedTailAndPreservesSnapshot(t *testing.T) {
	db := openStore(t, filepath.Join(t.TempDir(), "event-head.db"))
	const derived = "metrics.checkpoint"
	if err := db.WriteIf(nil, nil, []NewEvent{{Namespace: derived, Data: []byte("first")}}); err != nil {
		t.Fatal(err)
	}
	if err := db.ReadRecords(func(view RecordView) error {
		if got := view.EventHead(derived); got != 0 {
			t.Fatalf("derived-only log is its own source: %d", got)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.WriteIf(nil, nil, []NewEvent{{Namespace: "source", Data: []byte("fact")}, {Namespace: derived, Data: []byte("second")}}); err != nil {
		t.Fatal(err)
	}
	if err := db.ReadRecords(func(view RecordView) error {
		ev := view.Events(1, 1)
		if got := view.EventHead(derived); got != 2 || len(ev) != 1 || ev[0].ID != got || ev[0].Namespace != "source" {
			t.Fatalf("incorrect event head or page: %d %+v", got, ev)
		}
		ev[0].Data[0] = 'x'
		if string(view.Events(1, 1)[0].Data) != "fact" {
			t.Fatal("event page exposed memory owned by bbolt")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestRecordViewCancellationDuringPreparationRollsBack(t *testing.T) {
	db := openStore(t, filepath.Join(t.TempDir(), "canceled-writer.db"))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	err := db.WriteFromViewContext(ctx, func(RecordView) ([]Change, []NewEvent, error) {
		cancel()
		return []Change{{Namespace: "fixture", Key: "must-not-commit", Value: []byte("value")}},
			[]NewEvent{{Namespace: "fixture"}}, nil
	})
	wantError(t, err, context.Canceled)
	got, err := db.Get("fixture", "must-not-commit")
	must(t, err)
	if got != nil {
		t.Fatalf("canceled write stored %q", got)
	}
	requireEvents(t, db, 0, 10)
	must(t, db.Write(nil, []NewEvent{{Namespace: "fixture", Data: []byte("next")}}))
	requireEvents(t, db, 0, 10, Event{ID: 1, Namespace: "fixture", Data: []byte("next")})
}

type cancelWhenWriterAdmitted struct {
	context.Context
	cancel context.CancelFunc
}

func (ctx cancelWhenWriterAdmitted) Err() error {
	ctx.cancel()
	return ctx.Context.Err()
}

func TestRecordViewCancellationBeforePreparationSkipsWriter(t *testing.T) {
	db := openStore(t, filepath.Join(t.TempDir(), "preparation.db"))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	err := db.WriteFromViewContext(cancelWhenWriterAdmitted{ctx, cancel}, func(RecordView) ([]Change, []NewEvent, error) {
		t.Fatal("canceled writer entered preparation")
		return nil, nil, nil
	})
	wantError(t, err, context.Canceled)
	requireEvents(t, db, 0, 10)
}
