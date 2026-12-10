package tracking

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/store"
)

type interruptedFixture struct {
	local     *Local
	db        *store.Store
	artifacts *Artifacts
	task      Task
	run       Run
	claim     Reservation
}

// interruptedInvestigation publishes an investigation whose process stop was
// never confirmed, leaving its task in shaping/failed with a held claim. A
// recorded uncertain completion matches a live group at the stop check.
func interruptedInvestigation(t *testing.T, uncertain bool) interruptedFixture {
	t.Helper()
	l, db, task, claim, spec := investigationStoreFixture(t)
	run, err := l.BindInvestigation(claim, spec)
	require(t, err)
	resources := resourceFixtureSpec()
	resources.CommonDir = spec.CommonDir
	bundle, err := l.BeginRunResources(task.ProjectID, run.ID, resources)
	require(t, err)
	bundle, err = l.AdvanceRunResources(task.ProjectID, run.ID, bundle.Revision, ResourcesReady, resourceFixtureProof())
	require(t, err)
	_, launch, err := l.RecordHarnessLaunch(task.ProjectID, run.ID, run.Revision, bundle.Revision, "codex", nil)
	require(t, err)
	if uncertain {
		_, err = l.FinishHarnessExecution(launch, HarnessCompletion{Outcome: HarnessUncertain,
			Stdout: HarnessOutput{Unavailable: true}, Stderr: HarnessOutput{Unavailable: true}})
		require(t, err)
	}
	require(t, l.FinishInvestigation(run.ProjectID, run.ID, InvestigationResult{
		Outcome: InvestigationInterrupted, Message: "Shipit cannot confirm that the investigation process stopped.",
		Action: "Inspect the exact run and its process before deciding how to proceed.",
	}))
	failed, err := l.GetTask(task.ProjectID, task.ID)
	require(t, err)
	assertEqual(t, failed.Phase, PhaseShaping)
	assertEqual(t, failed.Status, StatusFailed)
	assertEqual(t, failed.InvestigationFailure, run.ID)
	artifacts, err := OpenArtifacts(l, t.TempDir())
	require(t, err)
	return interruptedFixture{l, db, artifacts, failed, run, claim}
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

func TestInterruptedClaimReleaseUnblocksShaping(t *testing.T) {
	for _, scenario := range []string{"uncertain completion", "no completion"} {
		t.Run(scenario, func(t *testing.T) {
			f := interruptedInvestigation(t, scenario == "uncertain completion")
			l, owner, task := f.local, f.task.ProjectID, f.task
			plan := planArtifact(t, f.artifacts, task)
			planV2, err := f.artifacts.AppendArtifact(owner, task.ID, plan.ArtifactID, ArtifactDraft{Title: "Implementation plan"}, strings.NewReader("Plan v2"))
			require(t, err)
			shared := PlanVersion{ArtifactID: planV2.ID, Version: planV2.Version}
			split := func(child TaskID, revision uint64) (SplitReceipt, error) {
				return l.SplitTask(owner, SplitInput{ChildID: child, Scope: "Child scope " + string(child), SplitOrigin: SplitOrigin{
					ParentID: task.ID, ParentRevision: revision, SharedPlan: shared, Title: "Child " + string(child), Actor: "operator"}})
			}

			// Every workflow decision cites the held claim until it is released.
			other := createTask(t, l, owner)
			single := l.Reservations(reservationSettings(t, `{"version":1,"global_concurrency":1}`))
			_, err = single.Reserve(owner, other.ID, other.Revision)
			assertError(t, err, ErrReservationCapacity)
			for _, input := range []DecisionInput{
				{Action: ReturnToShaping, Actor: "operator"},
				{Action: Release, Actor: "operator", Plan: shared},
				{Action: Repair, Actor: "operator"},
				{Action: RetryQA, Actor: "operator"},
			} {
				_, _, err := l.RecordHumanDecision(owner, task.ID, task.Revision, input)
				assertError(t, err, ErrInvestigationUnconfirmed)
			}
			_, err = split(taskID(901), task.Revision)
			assertError(t, err, ErrInvestigationUnconfirmed)

			entry, err := l.GetInboxEntry(owner, InboxID(f.run.ClaimID))
			require(t, err)
			assertEqual(t, entry.Kind, InboxInterruptedRun)
			_, err = l.ResolveInboxEntry(owner, entry.ID, entry.Revision, InboxResolutionInput{Actor: "operator", Disposition: InboxAcknowledged})
			require(t, err)

			calls := 0
			input := releaseInput(f)
			released, record, err := l.ReleaseInterruptedClaim(owner, task.ID, task.Revision, input, clearCheck(t, &calls))
			require(t, err)
			assertEqual(t, calls, 1)
			assertEqual(t, released.Phase, PhaseShaping)
			assertEqual(t, released.Status, StatusWaitingForUser)
			assertEqual(t, released.Revision, task.Revision+1)
			assertEqual(t, released.InvestigationFailure, RunID(""))
			assertEqual(t, released.DecisionVersion, task.DecisionVersion)
			if !record.Valid() || record.RunID != f.run.ID || record.ClaimID != f.claim.ID || record.InboxID != entry.ID ||
				record.ReviewedRevision != task.Revision || record.TaskRevision != released.Revision || record.InboxResolved ||
				record.ProcessCheck.Outcome != ProcessCheckClear || record.ConfirmedLive || !record.RecordedAt.Equal(released.UpdatedAt) {
				t.Fatalf("unexpected release record %+v", record)
			}
			stored, err := l.GetClaimRelease(owner, f.run.ID)
			require(t, err)
			assertEqual(t, stored, record)
			current, err := l.GetTask(owner, task.ID)
			require(t, err)
			assertEqual(t, current, released)

			// Capacity is free, while the run's history and workspace remain.
			_, err = l.Reservations(reservationSettings(t, "")).ActiveForTask(owner, task.ID)
			assertError(t, err, ErrNotFound)
			_, err = single.Reserve(owner, other.ID, other.Revision)
			require(t, err)
			execution, err := l.GetHarnessExecution(owner, f.run.ID)
			require(t, err)
			assertEqual(t, execution.CapacityReleased, false)
			bundle, err := l.GetRunResources(owner, f.run.ID)
			require(t, err)
			assertEqual(t, bundle.State, ResourcesReady)
			assertError(t, l.CheckRunResourceRemoval(owner, f.run.ID), ErrConflict)
			require(t, l.RecoverInterruptedExecutions(t.Context()))
			require(t, l.CheckInvestigationRunPurposes(t.Context()))

			// Repeating the same input returns the recorded decision only.
			replayed, again, err := l.ReleaseInterruptedClaim(owner, task.ID, task.Revision, input, clearCheck(t, &calls))
			require(t, err)
			assertEqual(t, calls, 1)
			assertEqual(t, again, record)
			assertEqual(t, replayed, released)
			different := input
			different.Note = "A different attestation"
			_, _, err = l.ReleaseInterruptedClaim(owner, task.ID, task.Revision, different, clearCheck(t, &calls))
			assertError(t, err, ErrConflict)
			_, _, err = l.ReleaseInterruptedClaim(owner, task.ID, released.Revision, input, clearCheck(t, &calls))
			assertError(t, err, ErrConflict)

			// Human-led shaping continues. Splitting keeps the parent revision,
			// and a split parent aggregates its children instead of a release.
			if scenario == "uncertain completion" {
				first, err := split(taskID(901), released.Revision)
				require(t, err)
				second, err := split(taskID(902), released.Revision)
				require(t, err)
				assertEqual(t, first.ParentID, task.ID)
				assertEqual(t, second.ParentID, task.ID)
				require(t, l.AddDependency(owner, second.Task.ID, first.Task.ID))
				parent, err := l.GetTask(owner, task.ID)
				require(t, err)
				assertEqual(t, parent.Revision, released.Revision)
			} else {
				built, decision := decide(t, l, released, Release, shared)
				assertEqual(t, built.Phase, PhaseBuild)
				assertEqual(t, decision.Valid(), true)
			}
			_, err = l.GetHarnessExecution(owner, f.run.ID)
			require(t, err)
		})
	}
}

func TestInterruptedClaimReleaseResolvesInboxOnlyWhenAsked(t *testing.T) {
	f := interruptedInvestigation(t, true)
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
	assertEqual(t, released.Status, StatusWaitingForUser)
	// The flag is not part of the recorded decision's identity.
	input.ResolveInbox = false
	_, again, err := l.ReleaseInterruptedClaim(owner, task.ID, task.Revision, input, clearCheck(t, &calls))
	require(t, err)
	assertEqual(t, again, record)
}

func TestInterruptedClaimReleaseRefusesLiveProcessesWithoutConfirmation(t *testing.T) {
	f := interruptedInvestigation(t, true)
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
	f := interruptedInvestigation(t, true)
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
	f := interruptedInvestigation(t, true)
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
	assertError(t, err, ErrTransition)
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

func TestInterruptedClaimReleaseRequiresInterruptedRecords(t *testing.T) {
	calls := 0
	t.Run("confirmed failure", func(t *testing.T) {
		l, _, task, claim, spec := investigationStoreFixture(t)
		run, err := l.BindInvestigation(claim, spec)
		require(t, err)
		require(t, l.FinishInvestigation(run.ProjectID, run.ID, InvestigationResult{Outcome: InvestigationFailed, Message: "failed", Action: "inspect"}))
		failed, err := l.GetTask(task.ProjectID, task.ID)
		require(t, err)
		_, _, err = l.ReleaseInterruptedClaim(task.ProjectID, task.ID, failed.Revision,
			ClaimReleaseInput{RunID: run.ID, Actor: "operator", Note: "stopped"}, clearCheck(t, &calls))
		assertError(t, err, ErrTransition)
	})
	for _, fault := range []string{"run", "harness", "inbox"} {
		t.Run(fault, func(t *testing.T) {
			f := interruptedInvestigation(t, true)
			owner := f.task.ProjectID
			switch fault {
			case "run":
				investigationWriteFault(t, f.db, runNamespace(owner), string(f.run.ID), map[string]string{"kind": "unknown"})
			case "harness":
				investigationWriteFault(t, f.db, harnessNamespace(owner), string(f.run.ID), nil)
			default:
				entry, err := f.local.GetInboxEntry(owner, InboxID(f.run.ClaimID))
				require(t, err)
				entry.Kind = InboxDecision
				investigationWriteFault(t, f.db, inboxNamespace(owner), string(entry.ID), entry)
			}
			input := releaseInput(f)
			input.ResolveInbox = true
			_, _, err := f.local.ReleaseInterruptedClaim(owner, f.task.ID, f.task.Revision, input, clearCheck(t, &calls))
			if !errors.Is(err, store.ErrCorrupt) {
				t.Fatalf("fault %s returned %v", fault, err)
			}
		})
	}
	assertEqual(t, calls, 0)
}

func TestInterruptedClaimAllowsStop(t *testing.T) {
	f := interruptedInvestigation(t, false)
	stopped, _, err := f.local.RecordHumanDecision(f.task.ProjectID, f.task.ID, f.task.Revision, DecisionInput{Action: Stop, Actor: "operator"})
	require(t, err)
	assertEqual(t, stopped.Stopped, true)
}
