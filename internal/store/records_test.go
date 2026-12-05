package store

import (
	"path/filepath"
	"reflect"
	"strings"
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
