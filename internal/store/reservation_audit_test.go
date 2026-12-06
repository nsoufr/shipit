package store_test

import (
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
	"github.com/contribyard/shipit/internal/tracking"
)

func TestReservationsRollBackOnLiveAuditAppendFailure(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "reservations.db")
	db, err := store.Open(path)
	mustReservation(t, err)
	t.Cleanup(func() { mustReservation(t, db.Close()) })
	settings, err := config.Load(filepath.Join(dir, "absent-config.json"))
	mustReservation(t, err)
	clock := func() time.Time { return time.Date(2026, 6, 4, 3, 2, 1, 42, time.UTC) }
	local := tracking.NewLocal(db, clock)
	owner := project.ID(strings.Repeat("a", 64))
	_, err = local.CreateProject(owner, tracking.ProjectDraft{Name: "Synthetic"})
	mustReservation(t, err)
	_, err = local.EnableProjectExecution(owner, 0, "operator")
	mustReservation(t, err)
	task, err := local.CreateTask(owner, tracking.NewTask{Title: "Fixture"})
	mustReservation(t, err)
	ledger := local.Reservations(settings)
	for _, action := range []string{"reserve", "release"} {
		t.Run(action, func(t *testing.T) {
			page, err := ledger.List(owner, tracking.PageRequest{})
			mustReservation(t, err)
			before, err := db.Events(0, 20)
			mustReservation(t, err)
			sequence, err := store.SwapFixtureEventSequence(db, ^uint64(0))
			mustReservation(t, err)
			var failed tracking.Reservation
			var claim tracking.Reservation
			if action == "reserve" {
				failed, err = ledger.Reserve(owner, task.ID, task.Revision)
			} else {
				claim = page.Items[0]
				failed, err = ledger.Release(owner, claim.ID, claim.Revision, "operator")
			}
			_, restore := store.SwapFixtureEventSequence(db, sequence)
			mustReservation(t, restore)
			if !errors.Is(err, store.ErrInvalid) || failed != (tracking.Reservation{}) {
				t.Fatalf("saturated audit allowed reservation mutation: %+v %v", failed, err)
			}
			after, err := ledger.List(owner, tracking.PageRequest{})
			mustReservation(t, err)
			if !reflect.DeepEqual(after, page) {
				t.Fatalf("history changed on failure: before %+v after %+v", page, after)
			}
			current, err := ledger.ActiveForTask(owner, task.ID)
			if action == "reserve" {
				if !errors.Is(err, tracking.ErrNotFound) {
					t.Fatalf("uncommitted reservation is visible: %+v %v", current, err)
				}
			} else if err != nil || current != claim {
				t.Fatalf("uncommitted release changed owner: %+v %v", current, err)
			}
			afterEvents, err := db.Events(0, 20)
			mustReservation(t, err)
			if !reflect.DeepEqual(afterEvents, before) {
				t.Fatalf("audit changed on failure: before %+v after %+v", before, afterEvents)
			}
			if action == "reserve" {
				_, err = ledger.Reserve(owner, task.ID, task.Revision)
			} else {
				_, err = ledger.Release(owner, claim.ID, claim.Revision, "operator")
			}
			mustReservation(t, err)
			events, err := db.Events(sequence, 20)
			mustReservation(t, err)
			if len(events) != 1 || events[0].ID != sequence+1 {
				t.Fatalf("audit gap after explicit retry: %+v", events)
			}
		})
	}
}

func mustReservation(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
