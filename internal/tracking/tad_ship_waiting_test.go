package tracking

import "testing"

func TestTADAdmitsDeliveredShipWaitingWithoutReopeningWorkflow(t *testing.T) {
	f := newTADFixture(t)
	f.task = advance(t, f.local, f.task, StartQA, f.task.PR)
	f.task = advance(t, f.local, f.task, ReportQAPass, f.task.PR)
	assertEqual(t, f.task.Phase, PhaseShip)
	assertEqual(t, f.task.Status, StatusWaitingForUser)
	schedule, route := readyTADFixture(t, f)
	owner, task := f.task.ProjectID, f.task.ID
	ledger := f.local.Reservations(reservationSettings(t, ""))
	_, err := ledger.Reserve(owner, task, f.task.Revision)
	assertError(t, err, ErrConflict)
	a, err := ledger.BeginTAD(owner, task, schedule.ID, 1, route)
	require(t, err)
	require(t, f.local.RecoverInterruptedExecutions(t.Context()))
	claim, err := ledger.ActiveForTask(owner, task)
	require(t, err)
	assertEqual(t, claim.TAD, true)
	_, err = f.local.BindRun(owner, claim.ID, claim.Revision)
	assertError(t, err, ErrConflict)
	bundle := tadRunResources(t, f, schedule, a, schedule.Subject.MergedRevision)
	_, grant, err := f.local.RecordHarnessLaunch(owner, a.RunID, 1, bundle.Revision, "codex", nil)
	require(t, err)
	_, err = f.local.FinishHarnessExecution(grant, HarnessCompletion{Outcome: HarnessStartFailed})
	require(t, err)
	require(t, f.local.FinishTAD(owner, a.RunID, "Synthetic launch failed.", nil))
	current, err := f.local.GetTask(owner, task)
	require(t, err)
	assertEqual(t, current.Delivery.State, DeliveryDeployed)
	assertEqual(t, current.Phase, PhaseShip)
	assertEqual(t, current.Status, StatusWaitingForUser)
	assertEqual(t, current.Revision, f.task.Revision)
}
