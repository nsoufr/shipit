package tracking

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/flow"
)

func TestPhaseScriptClaimsShareCardCapacityAndRecover(t *testing.T) {
	local, db := backendFixture(t)
	owner := projectID(87)
	createProject(t, local, owner)
	phase := flow.Phase{Name: "intake", Skills: map[string]string{"inspect": "SKILL.md"}, Autopilot: &flow.Autopilot{
		Skill: "inspect", Harness: "codex", Default: "on",
	}}
	view := FlowView{ProjectID: owner, Source: "user", Definition: flow.Definition{Phases: []flow.Phase{phase}, Done: "intake"}}
	view, err := local.ObserveAutopilots(t.Context(), view, "", 0)
	require(t, err)
	_, _, err = local.ReserveScriptRun(view, "intake", "")
	assertError(t, err, ErrConflict)
	phase.Autopilot.Script = "discover"
	_, _, err = local.ReserveScriptRun(view, "intake", "")
	assertError(t, err, ErrConflict)
	automatic, _, err := local.SelectAutopilot(view, "intake")
	require(t, err)
	assertEqual(t, automatic.ID, ClaimID(""))
	_, err = local.EnableProjectExecution(owner, 0, "fixture")
	require(t, err)
	_, _, err = local.ReserveScriptRun(view, "intake", TaskID("0123456789abcdef0123456789abcdef"))
	assertError(t, err, ErrConflict)
	task, err := local.CreateFlowTask(view, NewTask{Title: "Existing card"})
	require(t, err)

	claim, cardless, err := local.ReserveScriptRun(view, "intake", "")
	require(t, err)
	assertEqual(t, cardless.ID, TaskID(""))
	assertEqual(t, claim.TaskID, TaskID(""))
	run, err := local.BindRun(owner, claim.ID, claim.Revision)
	require(t, err)
	assertEqual(t, run.Phase, Phase("intake"))
	_, _, err = local.SelectAutopilot(view, "intake")
	assertError(t, err, ErrReservationCapacity)
	_, _, err = local.ReserveScriptRun(view, "intake", task.ID)
	assertError(t, err, ErrReservationCapacity)

	path := filepath.Join(t.TempDir(), "script-recovery.db")
	require(t, db.Backup(path))
	restarted := openFixture(t, path)
	local = NewLocal(restarted, func() time.Time { return fixtureTime })
	require(t, local.RecoverInterruptedExecutions(t.Context()))
	recovery, err := local.GetRecoveryReceipt(owner, claim.ID)
	require(t, err)
	assertEqual(t, recovery.Disposition, RecoveryNoLaunch)
	assertEqual(t, recovery.RunID, run.ID)
	cardClaim, got, err := local.ReserveScriptRun(view, "intake", task.ID)
	require(t, err)
	assertEqual(t, got.ID, task.ID)
	assertEqual(t, cardClaim.TaskID, task.ID)
	_, _, err = local.ReserveScriptRun(view, "intake", "")
	assertError(t, err, ErrReservationCapacity)
	_, err = local.Reservations(config.Config{}).Release(owner, cardClaim.ID, cardClaim.Revision, "fixture")
	require(t, err)
	fresh, _, err := local.ReserveScriptRun(view, "intake", "")
	require(t, err)
	_, err = local.Reservations(config.Config{}).Release(owner, fresh.ID, fresh.Revision, "fixture")
	require(t, err)
	all, err := local.Reservations(config.Config{}).List(owner, PageRequest{})
	require(t, err)
	assertEqual(t, len(all.Items), 3)
}

func TestPhaseScriptUncertainRunKeepsItsSlotWithoutACard(t *testing.T) {
	local, db := backendFixture(t)
	owner := projectID(89)
	enableReservations(t, local, owner)
	phase := flow.Phase{Name: "intake", Skills: map[string]string{"inspect": "SKILL.md"}, Autopilot: &flow.Autopilot{
		Skill: "inspect", Harness: "codex", Script: "discover", Default: "on",
	}}
	view := FlowView{ProjectID: owner, Source: "user", Definition: flow.Definition{Phases: []flow.Phase{phase}, Done: "intake"}}
	view, err := local.ObserveAutopilots(t.Context(), view, "", 0)
	require(t, err)
	claim, _, err := local.ReserveScriptRun(view, "intake", "")
	require(t, err)
	prepared, resources := readyHarnessRun(t, local, claim)
	intended, _, err := local.RecordHarnessLaunch(owner, prepared.ID, prepared.Revision, resources.Revision, "codex", nil)
	require(t, err)

	path := filepath.Join(t.TempDir(), "uncertain-recovery.db")
	require(t, db.Backup(path))
	restarted := openFixture(t, path)
	local = NewLocal(restarted, func() time.Time { return fixtureTime })
	require(t, local.RecoverInterruptedExecutions(t.Context()))
	receipt, err := local.GetRecoveryReceipt(owner, claim.ID)
	require(t, err)
	assertEqual(t, receipt.Disposition, RecoveryUncertain)
	assertEqual(t, receipt.RunID, intended.ID)
	entry, err := local.GetInboxEntry(owner, receipt.InboxID)
	require(t, err)
	assertEqual(t, entry.TaskID, TaskID(""))
	require(t, local.RecoverInterruptedExecutions(t.Context()))
	_, _, err = local.ReserveScriptRun(view, "intake", "")
	assertError(t, err, ErrReservationCapacity)
	reloaded, err := local.GetRun(owner, intended.ID)
	require(t, err)
	assertEqual(t, reloaded, intended)
	input := ClaimReleaseInput{RunID: intended.ID, Actor: "operator", Note: "Verified the prior process is gone.", ResolveInbox: true}
	inspect := func(RunResources) ProcessCheck {
		return ProcessCheck{Outcome: ProcessCheckLive, Directory: "/fixture", Processes: []LiveProcess{{PID: 42}}}
	}
	_, _, err = local.ReleaseInterruptedClaim(owner, "", 0, input, inspect)
	assertError(t, err, ErrClaimProcessLive)
	_, _, err = local.ReleaseInterruptedClaim(owner, "", 0, input, func(RunResources) ProcessCheck {
		return ProcessCheck{Outcome: ProcessCheckClear, Directory: "/fixture"}
	})
	require(t, err)
	next, _, err := local.ReserveScriptRun(view, "intake", "")
	require(t, err)
	if next.ID == claim.ID {
		t.Fatal("reused the old claim")
	}
}
