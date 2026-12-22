package tracking

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/flow"
	"github.com/contribyard/shipit/internal/harness"
	"github.com/contribyard/shipit/internal/store"
)

func interactiveRunFixture(t *testing.T) (*Local, *store.Store, FlowView, Task, Run, RunResources) {
	t.Helper()
	local, db := backendFixture(t)
	owner := projectID(55)
	enableReservations(t, local, owner)
	view, err := local.ObserveAutopilots(t.Context(), FlowView{ProjectID: owner, Source: "user", Definition: flow.Definition{
		Phases: []flow.Phase{{Name: "intake", Skills: map[string]string{"inspect": "SKILL.md"}, Autopilot: &flow.Autopilot{Skill: "inspect", Harness: "codex", Default: "on"}}, {Name: "done"}}, Done: "done",
	}}, "", 0)
	require(t, err)
	task, err := local.CreateFlowTask(view, NewTask{Title: "Interactive"})
	require(t, err)
	claim, _, err := local.SelectAutopilot(view, "intake")
	require(t, err)
	run, bundle := readyHarnessRun(t, local, claim)
	return local, db, view, task, run, bundle
}

func TestInteractiveLaunchConfirmsRunningOnlyAfterStart(t *testing.T) {
	local, db, view, task, run, bundle := interactiveRunFixture(t)
	owner := task.ProjectID
	grant, err := local.RecordInteractiveLaunch(owner, run.ID, run.Revision, bundle.Revision)
	require(t, err)
	actual, err := local.GetTask(owner, task.ID)
	require(t, err)
	assertEqual(t, actual.Status, StatusQueued)
	report := CardUpdate{Status: StatusComplete, Actor: "fixture", Summary: "complete", RunID: run.ID}
	_, err = local.UpdateCard(view, task.ID, task.Revision, report, true)
	assertError(t, err, ErrConflict)
	require(t, local.ConfirmInteractiveLaunch(grant))
	assertError(t, local.ConfirmInteractiveLaunch(grant), ErrConflict)
	actual, err = local.GetTask(owner, task.ID)
	require(t, err)
	assertEqual(t, actual.Status, StatusRunning)
	reported, err := local.InteractiveRunReported(grant)
	require(t, err)
	assertEqual(t, reported, false)
	_, err = local.UpdateCard(view, task.ID, actual.Revision, report, true)
	require(t, err)
	reported, err = local.InteractiveRunReported(grant)
	require(t, err)
	assertEqual(t, reported, true)
	_, err = local.Reservations(config.Config{}).ActiveForTask(owner, task.ID)
	require(t, err)
	killed := -1
	row, err := local.FinishHarnessExecution(grant, HarnessCompletion{Outcome: HarnessInteractiveReported, ExitCode: &killed,
		Stdout: HarnessOutput{Unavailable: true}, Stderr: HarnessOutput{Unavailable: true}})
	require(t, err)
	assertEqual(t, row.CapacityReleased, true)
	actual, err = local.GetTask(owner, task.ID)
	require(t, err)
	assertEqual(t, actual.Status, StatusComplete)
	end := fixtureTime.Add(time.Hour)
	reader := NewLocal(db, func() time.Time { return end })
	metrics, err := reader.QueryMetricsWithFlow(t.Context(), MetricsQuery{ProjectID: owner, From: fixtureTime.Add(-time.Hour), To: end}, view.Definition)
	require(t, err)
	assertEqual(t, metrics.Phases[0].AutopilotRuns, uint64(1))
	assertEqual(t, metrics.Phases[0].AutopilotFailures, uint64(0))
}

func TestInteractiveLaunchRejectsMissingJournalAndPrematureCompletion(t *testing.T) {
	local, db, view, task, run, bundle := interactiveRunFixture(t)
	owner := task.ProjectID
	assertError(t, local.ConfirmInteractiveLaunch(HarnessLaunch{run: run}), ErrInvalid)
	report := CardUpdate{Status: StatusComplete, Actor: "fixture", Summary: "complete", RunID: run.ID}
	_, err := local.UpdateCard(view, task.ID, task.Revision, report, true)
	assertError(t, err, ErrConflict)
	grant, err := local.RecordInteractiveLaunch(owner, run.ID, run.Revision, bundle.Revision)
	require(t, err)
	before := inboxEvents(t, db)
	missing := grant
	missing.run.ID = RunID("run_" + newID())
	assertError(t, local.ConfirmInteractiveLaunch(missing), ErrNotFound)
	exit := -1
	completion := HarnessCompletion{Outcome: HarnessInteractiveReported, ExitCode: &exit,
		Stdout: HarnessOutput{Unavailable: true}, Stderr: HarnessOutput{Unavailable: true}}
	_, err = local.FinishHarnessExecution(grant, completion)
	assertError(t, err, ErrInvalid)
	assertEqual(t, inboxEvents(t, db), before)
	status, err := local.GetNativeStatus(owner, task.ID)
	require(t, err)
	assertEqual(t, status.CandidateDetails[run.ID].State, DaemonRunUncertain)
	run = grant.run
	recoveryFixtureWrite(t, db, store.Change{Namespace: harnessNamespace(owner), Key: string(run.ID), Delete: true})
	assertError(t, local.ConfirmInteractiveLaunch(grant), store.ErrCorrupt)
	assertError(t, local.FinishAutopilotCard(run, true), store.ErrCorrupt)
	_, err = local.UpdateCard(view, task.ID, task.Revision, report, true)
	assertError(t, err, ErrConflict)
	actual, err := local.GetTask(owner, task.ID)
	require(t, err)
	assertEqual(t, actual, task)
}

func TestInteractiveLaunchDoesNotReopenAnAlreadyFinishedAttempt(t *testing.T) {
	local, _, _, task, run, bundle := interactiveRunFixture(t)
	grant, err := local.RecordInteractiveLaunch(task.ProjectID, run.ID, run.Revision, bundle.Revision)
	require(t, err)
	_, err = local.FinishHarnessExecution(grant, HarnessCompletion{Outcome: HarnessStartFailed})
	require(t, err)
	assertError(t, local.ConfirmInteractiveLaunch(grant), ErrConflict)
	actual, err := local.GetTask(task.ProjectID, task.ID)
	require(t, err)
	assertEqual(t, actual.Status, StatusFailed)
	stored, err := local.GetHarnessExecution(task.ProjectID, run.ID)
	require(t, err)
	assertEqual(t, stored.InteractiveStarted, false)
	assertEqual(t, stored.CapacityReleased, true)
	assertEqual(t, stored.Completion.Outcome, HarnessStartFailed)
}

func TestInteractiveRecoveryUsesTheConfirmedRevision(t *testing.T) {
	local, db, _, task, run, bundle := interactiveRunFixture(t)
	owner := task.ProjectID
	grant, err := local.RecordInteractiveLaunch(owner, run.ID, run.Revision, bundle.Revision)
	require(t, err)
	require(t, local.ConfirmInteractiveLaunch(grant))
	exit := -1
	_, err = local.FinishHarnessExecution(grant, HarnessCompletion{Outcome: HarnessInteractiveReported, ExitCode: &exit,
		Result: &harness.Result{Status: harness.ResultFailure}})
	assertError(t, err, ErrInvalid)
	require(t, local.FinishAutopilotCard(grant.run, true))
	actual, err := local.GetTask(owner, task.ID)
	require(t, err)
	assertEqual(t, actual.Status, StatusFailed)
	recoveryFixtureWrite(t, db, store.Change{Namespace: cardRunNamespace(owner, task.ID), Key: string(run.ID), Value: []byte("{}")})
	_, err = local.InteractiveRunReported(grant)
	assertError(t, err, store.ErrCorrupt)
}

func TestInteractiveLaunchRefusesHistoricalNonAutopilotRun(t *testing.T) {
	local, _, _, task, claim := runFixture(t)
	run, bundle := readyHarnessRun(t, local, claim)
	grant, err := local.RecordInteractiveLaunch(task.ProjectID, run.ID, run.Revision, bundle.Revision)
	assertError(t, err, ErrConflict)
	assertEqual(t, grant, HarnessLaunch{})
	stored, err := local.GetRun(task.ProjectID, run.ID)
	require(t, err)
	assertEqual(t, stored, run)
}

func TestInteractiveLaunchKeepsAnInterveningOperatorEdit(t *testing.T) {
	local, db, _, task, run, bundle := interactiveRunFixture(t)
	grant, err := local.RecordInteractiveLaunch(task.ProjectID, run.ID, run.Revision, bundle.Revision)
	require(t, err)
	edited := editEligibilityTask(t, local, task)
	before := inboxEvents(t, db)
	assertError(t, local.ConfirmInteractiveLaunch(grant), ErrConflict)
	assertEqual(t, inboxEvents(t, db), before)
	actual, err := local.GetTask(task.ProjectID, task.ID)
	require(t, err)
	assertEqual(t, actual, edited)
	row, err := local.GetHarnessExecution(task.ProjectID, run.ID)
	require(t, err)
	assertEqual(t, row.InteractiveStarted, false)
}

func TestPreparedRunCannotCarryInteractiveLaunchProof(t *testing.T) {
	local, db, _, task, run, _ := interactiveRunFixture(t)
	run.Interactive = true
	raw, err := json.Marshal(runRecord{Kind: run.State, Run: run})
	require(t, err)
	recoveryFixtureWrite(t, db, store.Change{Namespace: runNamespace(task.ProjectID), Key: string(run.ID), Value: raw})
	_, err = local.GetRun(task.ProjectID, run.ID)
	assertError(t, err, store.ErrCorrupt)
}

func TestPreparedAutopilotReleaseSurvivesIndependentRelease(t *testing.T) {
	local, db, view, task, run, _ := interactiveRunFixture(t)
	settings := reservationSettings(t, "")
	ledger := local.Reservations(settings)
	otherOwner := projectID(56)
	enableReservations(t, local, otherOwner)
	other := createTask(t, local, otherOwner)
	competing := takeReservation(t, ledger, other)
	require(t, local.FinishAutopilotCard(run, false))

	const actor = "Shipit autopilot"
	releasedAt := fixtureTime.Add(time.Minute)
	releaseClock := NewLocal(db, func() time.Time { return releasedAt })
	contended := NewLocal(db, func() time.Time {
		_, err := releaseClock.Reservations(settings).Release(otherOwner, competing.ID, competing.Revision, "operator")
		require(t, err)
		return fixtureTime
	})
	released, err := contended.Reservations(settings).Release(task.ProjectID, run.ClaimID, 1, actor)
	require(t, err)
	assertEqual(t, released.Revision, uint64(2))
	assertEqual(t, released.ReleasedAt, releasedAt)
	_, err = ledger.ActiveForTask(task.ProjectID, task.ID)
	assertError(t, err, ErrNotFound)
	failed, err := local.GetTask(task.ProjectID, task.ID)
	require(t, err)
	assertEqual(t, failed.Status, StatusFailed)
	_, err = local.UpdateCard(view, task.ID, failed.Revision, CardUpdate{Phase: failed.Phase, Status: StatusQueued, Actor: "operator"}, false)
	require(t, err)
	replacement, picked, err := local.SelectAutopilot(view, string(run.Phase))
	require(t, err)
	assertEqual(t, picked.ID, task.ID)
	if replacement.ID == "" || replacement.ID == run.ClaimID {
		t.Fatalf("expected new claim after requeue, got %+v", replacement)
	}
}
