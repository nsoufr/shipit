package tracking

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/flow"
	"github.com/contribyard/shipit/internal/store"
)

type interruptedFixture struct {
	local *Local
	db    *store.Store
	task  Task
	run   Run
	claim Reservation
}

// interruptedAutopilot leaves an interrupted card run with a held claim.
func interruptedAutopilot(t *testing.T, uncertain bool) interruptedFixture {
	t.Helper()

	l, db := backendFixture(t)
	owner := createProject(t, l, projectID(1)).ID
	enableEligibilityProject(t, l, owner)
	view := FlowView{ProjectID: owner, Definition: flow.Definition{Phases: []flow.Phase{{Name: "shaping", Skills: map[string]string{"inspect": "SKILL.md"}, Autopilot: &flow.Autopilot{Skill: "inspect", Harness: "codex", Default: "on"}}}, Done: "shaping"}, Source: "user"}
	view, err := l.ObserveAutopilots(t.Context(), view, "", 0)
	require(t, err)
	task, err := l.CreateFlowTask(view, NewTask{Title: "Interrupted work"})
	require(t, err)
	claim, _, err := l.SelectAutopilot(view, string(task.Phase))
	require(t, err)
	run, err := l.BindRun(owner, claim.ID, claim.Revision)
	require(t, err)
	bundle, err := l.BeginRunResources(owner, run.ID, resourceFixtureSpec())
	require(t, err)
	bundle, err = l.AdvanceRunResources(owner, run.ID, bundle.Revision, ResourcesReady, resourceFixtureProof())
	require(t, err)
	run, launch, err := l.RecordHarnessLaunch(owner, run.ID, run.Revision, bundle.Revision, "codex", nil)
	require(t, err)
	if uncertain {
		_, err = l.FinishHarnessExecution(launch, HarnessCompletion{Outcome: HarnessUncertain,
			Stdout: HarnessOutput{Unavailable: true}, Stderr: HarnessOutput{Unavailable: true}})
		require(t, err)
	} else {
		require(t, l.RecoverInterruptedExecutions(t.Context()))
	}
	failed, err := l.GetTask(owner, task.ID)
	require(t, err)
	assertEqual(t, failed.Phase, task.Phase)
	assertEqual(t, failed.Status, StatusFailed)
	return interruptedFixture{local: l, db: db, task: failed, run: run, claim: claim}
}

func clearCheck(t *testing.T, calls *int) func(RunResources) ProcessCheck {
	return func(bundle RunResources) ProcessCheck {
		*calls++
		return ProcessCheck{Outcome: ProcessCheckClear, Directory: filepath.Join(bundle.DataDir, "workspaces", string(bundle.RunID))}
	}
}

func releaseInput(f interruptedFixture) ClaimReleaseInput {
	return ClaimReleaseInput{RunID: f.run.ID, Actor: "operator", Note: "pgrep shows no process of this run; Codex MCP servers exited."}
}

func TestInterruptedClaimReleaseResolvesInboxOnlyWhenAsked(t *testing.T) {
	f := interruptedAutopilot(t, true)
	l, owner, task := f.local, f.task.ProjectID, f.task
	calls := 0
	input := releaseInput(f)
	_, _, err := l.ReleaseInterruptedClaim(owner, task.ID, task.Revision, input, clearCheck(t, &calls))
	assertError(t, err, ErrClaimInboxUnresolved)
	assertError(t, err, ErrConflict)
	assertEqual(t, calls, 0)
	unchanged, err := l.GetTask(owner, task.ID)
	require(t, err)
	assertEqual(t, unchanged, task)
	_, err = l.Reservations(reservationSettings(t, "")).ActiveForTask(owner, task.ID)
	require(t, err)

	input.ResolveInbox = true
	released, record, err := l.ReleaseInterruptedClaim(owner, task.ID, task.Revision, input, clearCheck(t, &calls))
	require(t, err)
	assertEqual(t, record.InboxResolved, true)
	entry, err := l.GetInboxEntry(owner, record.InboxID)
	require(t, err)
	if entry.Resolution == nil || entry.Resolution.Actor != input.Actor || entry.Resolution.Note != input.Note ||
		entry.Resolution.Disposition != InboxAcknowledged || !entry.Resolution.At.Equal(record.RecordedAt) {
		t.Fatalf("inbox entry was not resolved with the release: %+v", entry)
	}
	assertEqual(t, released.Status, task.Status)
	// The flag is not part of the recorded decision's identity.
	input.ResolveInbox = false
	_, again, err := l.ReleaseInterruptedClaim(owner, task.ID, task.Revision, input, clearCheck(t, &calls))
	require(t, err)
	assertEqual(t, again, record)
}

func TestInterruptedClaimReleaseRefusesLiveProcessesWithoutConfirmation(t *testing.T) {
	f := interruptedAutopilot(t, true)
	l, owner, task := f.local, f.task.ProjectID, f.task
	live := func(bundle RunResources) ProcessCheck {
		return ProcessCheck{Outcome: ProcessCheckLive, Directory: "/synthetic/data/workspaces/run",
			Processes: []LiveProcess{{PID: 4242, Command: "node mcp-server"}}}
	}
	input := releaseInput(f)
	input.ResolveInbox = true
	_, _, err := l.ReleaseInterruptedClaim(owner, task.ID, task.Revision, input, live)
	assertError(t, err, ErrClaimProcessLive)
	_, err = l.Reservations(reservationSettings(t, "")).ActiveForTask(owner, task.ID)
	require(t, err)
	entry, err := l.GetInboxEntry(owner, InboxID(f.run.ClaimID))
	require(t, err)
	assertEqual(t, entry.Resolution, (*InboxResolution)(nil))

	input.ConfirmLive = true
	_, record, err := l.ReleaseInterruptedClaim(owner, task.ID, task.Revision, input, live)
	require(t, err)
	if !record.ConfirmedLive || record.ProcessCheck.Outcome != ProcessCheckLive || record.ProcessCheck.Processes[0].PID != 4242 {
		t.Fatalf("live confirmation was not recorded: %+v", record)
	}
}

func TestInterruptedClaimReleaseRecordsUnavailableCheck(t *testing.T) {
	f := interruptedAutopilot(t, true)
	input := releaseInput(f)
	input.ResolveInbox = true
	_, record, err := f.local.ReleaseInterruptedClaim(f.task.ProjectID, f.task.ID, f.task.Revision, input, func(RunResources) ProcessCheck {
		return ProcessCheck{Outcome: ProcessCheckUnavailable, Directory: "/synthetic/data/workspaces/run"}
	})
	require(t, err)
	assertEqual(t, record.ProcessCheck.Outcome, ProcessCheckUnavailable)
	assertEqual(t, record.ConfirmedLive, false)
}

func TestInterruptedClaimReleaseRefusals(t *testing.T) {
	f := interruptedAutopilot(t, true)
	l, owner, task := f.local, f.task.ProjectID, f.task
	calls := 0
	check := clearCheck(t, &calls)
	input := releaseInput(f)
	input.ResolveInbox = true
	for _, bad := range []ClaimReleaseInput{{}, {RunID: input.RunID, Actor: "operator"}, {RunID: input.RunID, Note: "note"},
		{RunID: input.RunID, Actor: "operator", Note: strings.Repeat("n", maxClaimReleaseNote+1)}} {
		_, _, err := l.ReleaseInterruptedClaim(owner, task.ID, task.Revision, bad, check)
		assertError(t, err, ErrInvalid)
	}
	_, _, err := l.ReleaseInterruptedClaim(owner, task.ID, task.Revision, input, nil)
	assertError(t, err, ErrInvalid)
	_, _, err = l.ReleaseInterruptedClaim(owner, task.ID, 0, input, check)
	assertError(t, err, ErrInvalid)
	_, _, err = l.ReleaseInterruptedClaim(owner, taskID(999), task.Revision, input, check)
	assertError(t, err, ErrNotFound)
	_, _, err = l.ReleaseInterruptedClaim(owner, task.ID, task.Revision-1, input, check)
	assertError(t, err, ErrConflict)
	wrong := input
	wrong.RunID = runIDForClaim(ClaimID(strings.Repeat("c", 32)))
	_, _, err = l.ReleaseInterruptedClaim(owner, task.ID, task.Revision, wrong, check)
	assertError(t, err, ErrClaimRunMismatch)
	other := createTask(t, l, owner)
	_, _, err = l.ReleaseInterruptedClaim(owner, other.ID, other.Revision, input, check)
	assertError(t, err, ErrClaimNotHeld)
	for _, invalid := range []ProcessCheck{
		{Outcome: ProcessCheckClear, Directory: "relative"},
		{Outcome: ProcessCheckLive, Directory: "/synthetic"},
		{Outcome: ProcessCheckClear, Directory: "/synthetic", Processes: []LiveProcess{{PID: 1}}},
		{Outcome: ProcessCheckLive, Directory: "/synthetic", Processes: []LiveProcess{{PID: 0}}},
		{Outcome: "unknown", Directory: "/synthetic"},
	} {
		_, _, err = l.ReleaseInterruptedClaim(owner, task.ID, task.Revision, input, func(RunResources) ProcessCheck { return invalid })
		assertError(t, err, ErrInvalid)
	}
	assertEqual(t, calls, 0)
	_, err = l.GetClaimRelease("invalid", f.run.ID)
	assertError(t, err, ErrInvalid)
	_, err = l.GetClaimRelease(owner, f.run.ID)
	assertError(t, err, ErrNotFound)

	// A writer that changes the observed records first wins.
	entry, err := l.GetInboxEntry(owner, InboxID(f.run.ClaimID))
	require(t, err)
	contender := NewLocal(f.db, func() time.Time {
		_, err := l.ResolveInboxEntry(owner, entry.ID, entry.Revision, InboxResolutionInput{Actor: "other", Disposition: InboxDismissed})
		require(t, err)
		return fixtureTime
	})
	_, _, err = contender.ReleaseInterruptedClaim(owner, task.ID, task.Revision, input, check)
	assertError(t, err, ErrConflict)
	stale := NewLocal(f.db, func() time.Time { return time.Time{} })
	_, _, err = stale.ReleaseInterruptedClaim(owner, task.ID, task.Revision, input, check)
	assertError(t, err, ErrInvalid)
	unchanged, err := l.GetTask(owner, task.ID)
	require(t, err)
	assertEqual(t, unchanged, task)

	// The record is scoped to its project.
	_, record, err := l.ReleaseInterruptedClaim(owner, task.ID, task.Revision, input, check)
	require(t, err)
	_, err = l.GetClaimRelease(projectID(77), f.run.ID)
	assertError(t, err, ErrNotFound)
	_, _, err = l.ReleaseInterruptedClaim(owner, other.ID, task.Revision, input, check)
	assertError(t, err, ErrConflict)
	record.Note = ""
	investigationWriteFault(t, f.db, claimReleaseNamespace, string(f.run.ID), record)
	_, _, err = l.ReleaseInterruptedClaim(owner, task.ID, task.Revision, input, check)
	assertError(t, err, store.ErrCorrupt)
	_, err = l.GetHarnessExecution(owner, f.run.ID)
	assertError(t, err, store.ErrCorrupt)
}

// The release fences the records it depends on, not the shared reservation
// counters. A reservation of another task, in this or another project, that
// lands while the daemon inspects the workspace neither refuses the release
// nor loses its own count. A change to the released task, its claim or its
// notice in the same window still refuses it with nothing written.
func TestInterruptedClaimReleaseFencesOnlyItsOwnRecords(t *testing.T) {
	for _, mode := range []string{"other project", "same project"} {
		t.Run("unrelated reservation in "+mode, func(t *testing.T) {
			f := interruptedAutopilot(t, true)
			l, owner, task := f.local, f.task.ProjectID, f.task
			ledger := l.Reservations(reservationSettings(t, ""))
			otherOwner := owner
			if mode == "other project" {
				otherOwner = projectID(2)
				enableReservations(t, l, otherOwner)
			}
			other := createTask(t, l, otherOwner)
			input := releaseInput(f)
			input.ResolveInbox = true
			// The unrelated writer's clock is ahead; the release still
			// follows the latest reservation mutation.
			later := fixtureTime.Add(time.Minute)
			ahead := NewLocal(f.db, func() time.Time { return later }).Reservations(reservationSettings(t, ""))
			var unrelated Reservation
			released, record, err := l.ReleaseInterruptedClaim(owner, task.ID, task.Revision, input, func(bundle RunResources) ProcessCheck {
				unrelated = takeReservation(t, ahead, other)
				return ProcessCheck{Outcome: ProcessCheckClear, Directory: filepath.Join(bundle.DataDir, "workspaces", string(bundle.RunID))}
			})
			require(t, err)
			assertEqual(t, released.Revision, task.Revision+1)
			assertEqual(t, record.TaskRevision, released.Revision)
			assertEqual(t, record.RecordedAt, later)
			assertEqual(t, released.UpdatedAt, later)

			// Interrupted claim, unrelated claim, then the release.
			head, _, err := readReservationHead(f.db)
			require(t, err)
			assertEqual(t, head, reservationHead{Generation: 3, Active: 1, UpdatedAt: record.RecordedAt})
			_, err = ledger.ActiveForTask(owner, task.ID)
			assertError(t, err, ErrNotFound)
			active, err := ledger.ActiveForTask(otherOwner, other.ID)
			require(t, err)
			assertEqual(t, active, unrelated)
			// Both lifecycles remain consistent with the shared counters.
			_, err = l.GetHarnessExecution(owner, f.run.ID)
			require(t, err)
			_, err = ledger.Release(otherOwner, unrelated.ID, unrelated.Revision, "operator")
			require(t, err)
			head, _, err = readReservationHead(f.db)
			require(t, err)
			assertEqual(t, head.Active, uint64(0))
			assertEqual(t, head.Generation, uint64(4))
			_, again, err := l.ReleaseInterruptedClaim(owner, task.ID, task.Revision, input, clearCheck(t, new(int)))
			require(t, err)
			assertEqual(t, again, record)
		})
	}
	for _, mode := range []string{"task edited", "notice resolved", "release recorded", "counters lost"} {
		t.Run(mode, func(t *testing.T) {
			f := interruptedAutopilot(t, true)
			l, owner, task := f.local, f.task.ProjectID, f.task
			input := releaseInput(f)
			input.ResolveInbox = true
			var recorded ClaimRelease
			_, _, err := l.ReleaseInterruptedClaim(owner, task.ID, task.Revision, input, func(bundle RunResources) ProcessCheck {
				switch mode {
				case "task edited":
					_, err := l.UpdateTask(owner, task.ID, task.Revision, TaskDraft{Title: "Edited meanwhile", Description: task.Description, Priority: task.Priority})
					require(t, err)
				case "notice resolved":
					entry, err := l.GetInboxEntry(owner, InboxID(f.run.ClaimID))
					require(t, err)
					_, err = l.ResolveInboxEntry(owner, entry.ID, entry.Revision, InboxResolutionInput{Actor: "other", Disposition: InboxDismissed})
					require(t, err)
				case "counters lost":
					investigationWriteFault(t, f.db, reservationHeadNamespace, reservationHeadKey, reservationHead{Generation: 2, Active: 0, UpdatedAt: fixtureTime})
				case "release recorded":
					var err error
					_, recorded, err = l.ReleaseInterruptedClaim(owner, task.ID, task.Revision, input, clearCheck(t, new(int)))
					require(t, err)
				}
				return ProcessCheck{Outcome: ProcessCheckClear, Directory: filepath.Join(bundle.DataDir, "workspaces", string(bundle.RunID))}
			})
			if mode == "counters lost" {
				assertError(t, err, store.ErrCorrupt)
				_, err = l.GetClaimRelease(owner, f.run.ID)
				assertError(t, err, ErrNotFound)
				return
			}
			assertError(t, err, ErrConflict)
			stored, err := l.GetClaimRelease(owner, f.run.ID)
			if mode == "release recorded" {
				require(t, err)
				assertEqual(t, stored, recorded)
				return
			}
			assertError(t, err, ErrNotFound)
			_, err = l.Reservations(reservationSettings(t, "")).ActiveForTask(owner, task.ID)
			require(t, err)
			head, _, err := readReservationHead(f.db)
			require(t, err)
			assertEqual(t, head.Active, uint64(1))
			assertEqual(t, head.Generation, uint64(1))
		})
	}
}
