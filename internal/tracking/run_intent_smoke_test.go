package tracking

import (
	"path/filepath"
	"testing"
	"time"
)

func TestExecutionRunIntentSmoke(t *testing.T) {
	path := filepath.Join(t.TempDir(), "run-intent.db")
	at := time.Date(2026, 7, 5, 14, 13, 12, 113, time.UTC)
	clock := func() time.Time { return at }
	owner := projectID(1)
	settings := reservationSettings(t, `{"version":1,"backend":"todoist","global_concurrency":1}`)
	db := openFixture(t, path)
	local := NewLocal(db, clock)
	enableReservations(t, local, owner)
	task := createTask(t, local, owner)
	ledger := local.Reservations(settings)
	claim, selected, err := ledger.SelectAndReserve(owner, nil)
	require(t, err)
	if !selected || claim.TaskID != task.ID {
		t.Fatalf("unexpected synthetic selection %+v, selected %t", claim, selected)
	}
	_, err = local.RunForClaim(owner, claim.ID)
	assertError(t, err, ErrNotFound)
	prepared := bindFixtureRun(t, local, claim)
	require(t, db.Close())

	db = openFixture(t, path)
	local = NewLocal(db, clock)
	observed, err := local.RunForClaim(owner, claim.ID)
	require(t, err)
	assertEqual(t, observed, prepared)
	assertEqual(t, observed.State, RunPrepared)
	assertEqual(t, observed.LaunchIntentAt, time.Time{})
	// Discard the response to model a caller losing it after commit.
	_, _, _ = local.RecordLaunchIntent(owner, prepared.ID, 1, nil)
	require(t, db.Close())

	db = openFixture(t, path)
	local = NewLocal(db, clock)
	replayed := bindFixtureRun(t, local, claim)
	assertEqual(t, replayed.ID, prepared.ID)
	assertEqual(t, replayed.State, RunLaunchIntended)
	assertEqual(t, replayed.LaunchIntentAt, at)
	expectRunIntentError(t, local, owner, prepared.ID, 1, nil, ErrConflict)
	observed, grant, err := local.RecordLaunchIntent(owner, prepared.ID, replayed.Revision, nil)
	require(t, err)
	assertEqual(t, grant, false)
	assertEqual(t, observed, replayed)
	page, err := local.ListRuns(owner, PageRequest{Limit: 1})
	require(t, err)
	assertEqual(t, page, Page[Run]{Items: []Run{replayed}})
	active, err := local.Reservations(settings).ActiveForTask(owner, task.ID)
	require(t, err)
	assertEqual(t, active, claim)
	current, err := local.GetTask(owner, task.ID)
	require(t, err)
	assertEqual(t, current, task)
	events := inboxEvents(t, db)
	assertEqual(t, len(events), 6)
	assertEqual(t, events[4].Namespace, fixtureRunAudit)
	assertEqual(t, events[5].Namespace, fixtureRunAudit)
	t.Log("real bbolt reopen retained an unbound claim, a prepared run, and a persisted intent after a simulated lost response; replay granted no launch")
}
