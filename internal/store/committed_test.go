package store

import (
	"path/filepath"
	"testing"
)

func closed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

func TestCommittedAnnouncesOnlySuccessfulWrites(t *testing.T) {
	db := openStore(t, filepath.Join(t.TempDir(), "committed.db"))
	first := db.Committed()
	if db.Committed() != first || closed(first) {
		t.Fatal("waiters before a commit must share one open channel")
	}
	// A rejected write commits nothing, so it wakes no one.
	if err := db.WriteIf([]Condition{{Namespace: "runs", Key: "alpha", Expected: []byte("x")}}, nil,
		[]NewEvent{{Namespace: "runs", Data: []byte("rejected")}}); err != ErrConflict {
		t.Fatalf("conditional write = %v", err)
	}
	if closed(first) {
		t.Fatal("a failed write announced a commit")
	}
	write(t, db, nil, []NewEvent{{Namespace: "runs", Data: []byte("committed")}})
	if !closed(first) {
		t.Fatal("a commit did not wake its waiters")
	}
	next := db.Committed()
	if next == first || closed(next) {
		t.Fatal("a later waiter must wait for the next commit")
	}
	// A commit without waiters leaves nothing to close.
	write(t, db, nil, []NewEvent{{Namespace: "runs", Data: []byte("second")}})
	write(t, db, nil, []NewEvent{{Namespace: "runs", Data: []byte("third")}})
	if !closed(next) || closed(db.Committed()) {
		t.Fatal("commit announcements are not one per waiting generation")
	}
}
