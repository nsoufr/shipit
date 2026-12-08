package tracking

import (
	"testing"

	"github.com/contribyard/shipit/internal/store"
)

func TestTADRecoveryDoesNotReleaseAnOrphanedTypedClaim(t *testing.T) {
	f := newTADFixture(t)
	schedule, route := readyTADFixture(t, f)
	owner, task := f.task.ProjectID, f.task.ID
	ledger := f.local.Reservations(reservationSettings(t, ""))
	a, err := ledger.BeginTAD(owner, task, schedule.ID, 1, route)
	require(t, err)
	run, err := f.local.GetRun(owner, a.RunID)
	require(t, err)
	damageDeliveryFixture(t, f.db, runBindingNamespace(owner), string(run.ClaimID), nil)
	damageDeliveryFixture(t, f.db, runNamespace(owner), string(run.ID), nil)
	assertError(t, f.local.RecoverInterruptedExecutions(t.Context()), store.ErrCorrupt)
	_, err = f.local.BindRun(owner, run.ClaimID, 1)
	assertError(t, err, store.ErrCorrupt)
	_, _, err = f.local.FindNativeTarget(owner, task, "")
	assertError(t, err, ErrNativeBusy)
	_, err = ledger.Release(owner, run.ClaimID, 1, "Unproven stop")
	assertError(t, err, ErrConflict)
	active, err := ledger.ActiveForTask(owner, task)
	require(t, err)
	assertEqual(t, active.ID, run.ClaimID)
	assertEqual(t, active.TAD, true)
}
