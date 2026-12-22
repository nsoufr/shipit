package tracking

import (
	"testing"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/flow"
)

func TestInteractiveLaunchConfirmsRunningOnlyAfterStart(t *testing.T) {
	local, _ := backendFixture(t)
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
}
