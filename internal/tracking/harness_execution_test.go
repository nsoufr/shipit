package tracking

import (
	"encoding/json"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/harness"
	"github.com/contribyard/shipit/internal/store"
)

func readyHarnessRun(t *testing.T, local *Local, claim Reservation) (Run, RunResources) {
	t.Helper()
	prepared := bindFixtureRun(t, local, claim)
	bundle, err := local.BeginRunResources(claim.ProjectID, prepared.ID, resourceFixtureSpec())
	require(t, err)
	bundle, err = local.AdvanceRunResources(claim.ProjectID, prepared.ID, bundle.Revision, ResourcesReady, resourceFixtureProof())
	require(t, err)
	return prepared, bundle
}

func TestHarnessIntentBlocksUnprovenCapacityRelease(t *testing.T) {
	local, db, ledger, task, claim := runFixture(t)
	prepared, bundle := readyHarnessRun(t, local, claim)
	intended, _, err := local.RecordHarnessLaunch(task.ProjectID, prepared.ID, prepared.Revision, bundle.Revision, "synthetic", nil)
	require(t, err)
	before := inboxEvents(t, db)
	_, err = ledger.Release(task.ProjectID, claim.ID, claim.Revision, "unverified operator statement")
	assertError(t, err, ErrConflict)
	assertEqual(t, inboxEvents(t, db), before)
	active, err := ledger.ActiveForTask(task.ProjectID, task.ID)
	require(t, err)
	assertEqual(t, active, claim)
	run, err := local.GetRun(task.ProjectID, prepared.ID)
	require(t, err)
	assertEqual(t, run, intended)
}

func TestHarnessManagedIntentFencesConcurrentGenericRelease(t *testing.T) {
	for _, first := range []string{"release", "launch"} {
		t.Run(first, func(t *testing.T) {
			local, db, ledger, task, claim := runFixture(t)
			run, bundle := readyHarnessRun(t, local, claim)
			calls := 0
			delayed := NewLocal(db, func() time.Time {
				calls++
				if first == "release" {
					_, err := ledger.Release(task.ProjectID, claim.ID, claim.Revision, "release before intent")
					require(t, err)
				} else {
					_, _, err := local.RecordHarnessLaunch(task.ProjectID, run.ID, run.Revision, bundle.Revision, "synthetic", nil)
					require(t, err)
				}
				return fixtureTime
			})
			if first == "release" {
				_, grant, err := delayed.RecordHarnessLaunch(task.ProjectID, run.ID, run.Revision, bundle.Revision, "synthetic", nil)
				assertError(t, err, ErrConflict)
				assertEqual(t, grant, HarnessLaunch{})
				_, err = local.GetHarnessExecution(task.ProjectID, run.ID)
				assertError(t, err, ErrNotFound)
				stored, err := local.GetRun(task.ProjectID, run.ID)
				require(t, err)
				assertEqual(t, stored, run)
			} else {
				_, err := delayed.Reservations(reservationSettings(t, "")).Release(task.ProjectID, claim.ID, claim.Revision, "racing release")
				assertError(t, err, ErrConflict)
				stored, err := local.GetHarnessExecution(task.ProjectID, run.ID)
				require(t, err)
				assertEqual(t, stored.Completion, nil)
				active, err := ledger.ActiveForTask(task.ProjectID, task.ID)
				require(t, err)
				assertEqual(t, active, claim)
			}
			assertEqual(t, calls, 1)
		})
	}
}

func TestHarnessCompletionIsAtomicAndRetriableOnlyAsMetadata(t *testing.T) {
	local, db, ledger, task, claim := runFixture(t)
	owner := task.ProjectID
	run, bundle := readyHarnessRun(t, local, claim)
	_, _, err := local.RecordHarnessLaunch(owner, run.ID, 1, bundle.Revision, "bad adapter name", nil)
	assertError(t, err, ErrInvalid)
	_, _, err = local.RecordHarnessLaunch(owner, run.ID, 1, bundle.Revision+1, "synthetic", nil)
	assertError(t, err, ErrConflict)
	_, err = local.GetHarnessExecution("invalid-project", run.ID)
	assertError(t, err, ErrInvalid)
	_, err = local.GetHarnessExecution(projectID(2), run.ID)
	assertError(t, err, ErrNotFound)
	_, err = local.GetHarnessExecution(owner, run.ID)
	assertError(t, err, ErrNotFound)
	_, err = local.FinishHarnessExecution(HarnessLaunch{}, HarnessCompletion{Outcome: HarnessStartFailed})
	assertError(t, err, ErrInvalid)

	future := fixtureTime.Add(time.Hour)
	intended, launch, err := NewLocal(db, func() time.Time { return future }).RecordHarnessLaunch(owner, run.ID, 1, bundle.Revision, "synthetic", nil)
	require(t, err)
	_, replay, err := local.RecordHarnessLaunch(owner, run.ID, intended.Revision, bundle.Revision, "synthetic", nil)
	assertError(t, err, ErrConflict)
	assertEqual(t, replay, HarnessLaunch{})
	_, err = local.AdvanceRunResources(owner, run.ID, bundle.Revision, ResourcesRemoving, bundle.Worktree)
	assertError(t, err, ErrConflict)

	// The first terminal comparison loses to an unrelated membership change.
	// The retried transaction produces exactly one completion and claim release.
	other := createTask(t, local, owner)
	at := fixtureTime.Add(-time.Hour)
	before := inboxEvents(t, db)
	calls := 0
	stopped := HarnessCompletion{Outcome: HarnessStartFailed}
	delayed := NewLocal(db, func() time.Time {
		calls++
		if calls == 1 {
			takeReservation(t, ledger, other)
		}
		return at
	})
	result, err := delayed.FinishHarnessExecution(launch, stopped)
	require(t, err)
	assertEqual(t, calls, 2)
	assertEqual(t, result.FinishedAt, future)
	assertEqual(t, result.CapacityReleased, true)
	events := inboxEvents(t, db)[len(before):]
	assertEqual(t, len(events), 3)
	assertEqual(t, events[0].Namespace, reservationAuditNamespace)
	assertEqual(t, events[1].Namespace, harnessAuditNamespace)
	assertEqual(t, events[2].Namespace, reservationAuditNamespace)
	released, err := ledger.Release(owner, claim.ID, 2, "read only")
	require(t, err)
	assertEqual(t, released.ReleasedAt, fixtureTime)
	after := inboxEvents(t, db)
	stored, err := local.FinishHarnessExecution(launch, stopped)
	require(t, err)
	assertEqual(t, stored, result)
	_, err = local.FinishHarnessExecution(launch, HarnessCompletion{Outcome: HarnessUncertain})
	assertError(t, err, ErrConflict)
	assertEqual(t, inboxEvents(t, db), after)
	assertEqual(t, bindFixtureRun(t, local, claim), intended)
}

func TestHarnessCompletionRetainsIntentOnFailedPublication(t *testing.T) {
	for _, scenario := range []string{"clock", "contention", "ledger exhausted", "corrupt active index", "corrupt run", "foreign grant"} {
		t.Run(scenario, func(t *testing.T) {
			local, db, ledger, task, claim := runFixture(t)
			owner := task.ProjectID
			run, bundle := readyHarnessRun(t, local, claim)
			_, launch, err := local.RecordHarnessLaunch(owner, run.ID, run.Revision, bundle.Revision, "synthetic", nil)
			require(t, err)
			runtime := local
			want := ErrConflict
			calls := 0
			switch scenario {
			case "clock":
				runtime = NewLocal(db, func() time.Time { return time.Time{} })
				want = ErrInvalid
			case "contention":
				runtime = NewLocal(db, func() time.Time {
					calls++
					task = editEligibilityTask(t, local, task)
					return fixtureTime
				})
			case "ledger exhausted":
				raw, err := json.Marshal(reservationHead{Generation: math.MaxUint64, Active: 1, UpdatedAt: fixtureTime})
				require(t, err)
				recoveryFixtureWrite(t, db, store.Change{Namespace: reservationHeadNamespace, Key: reservationHeadKey, Value: raw})
			case "corrupt active index":
				recoveryFixtureWrite(t, db, store.Change{Namespace: reservationActiveNamespace, Key: "unexpected", Value: []byte(claim.ID)})
				want = store.ErrCorrupt
			case "corrupt run":
				recoveryFixtureWrite(t, db, store.Change{Namespace: runNamespace(owner), Key: string(run.ID), Value: []byte("{}")})
				want = store.ErrCorrupt
			case "foreign grant":
				launch.run.CreatedAt = launch.run.CreatedAt.Add(-time.Minute)
			}
			before := inboxEvents(t, db)
			_, err = runtime.FinishHarnessExecution(launch, HarnessCompletion{Outcome: HarnessStartFailed})
			assertError(t, err, want)
			after := inboxEvents(t, db)[len(before):]
			if scenario == "contention" {
				assertEqual(t, calls, 32)
				assertEqual(t, len(after), calls)
			} else {
				assertEqual(t, len(after), 0)
			}
			if slices.ContainsFunc(after, func(event store.Event) bool {
				return event.Namespace == harnessAuditNamespace || event.Namespace == reservationAuditNamespace
			}) {
				t.Fatal("failed process publication wrote a completion or released a claim")
			}
			if want != store.ErrCorrupt {
				active, err := ledger.ActiveForTask(owner, task.ID)
				require(t, err)
				assertEqual(t, active, claim)
				stored, err := local.GetHarnessExecution(owner, run.ID)
				require(t, err)
				assertEqual(t, stored.Completion, nil)
			}
		})
	}
}

func TestHarnessRejectsDamagedAttemptOrResourceRecords(t *testing.T) {
	for _, scenario := range []string{"missing attempt", "malformed attempt", "foreign task", "premature completion", "false release", "invalid outcome", "missing resource"} {
		t.Run(scenario, func(t *testing.T) {
			local, db, ledger, task, claim := runFixture(t)
			owner := task.ProjectID
			run, bundle := readyHarnessRun(t, local, claim)
			_, launch, err := local.RecordHarnessLaunch(owner, run.ID, run.Revision, bundle.Revision, "synthetic", nil)
			require(t, err)
			row, err := local.GetHarnessExecution(owner, run.ID)
			require(t, err)
			ns, key := harnessNamespace(owner), string(run.ID)
			switch scenario {
			case "missing attempt":
				recoveryFixtureWrite(t, db, store.Change{Namespace: ns, Key: key, Delete: true})
				_, err := ledger.Release(owner, claim.ID, claim.Revision, "unverified")
				assertError(t, err, store.ErrCorrupt)
			case "malformed attempt":
				recoveryFixtureWrite(t, db, store.Change{Namespace: ns, Key: key, Value: []byte("{}")})
			case "missing resource":
				recoveryFixtureWrite(t, db, store.Change{Namespace: resourceNamespace(owner), Key: key, Delete: true})
			default:
				switch scenario {
				case "foreign task":
					row.TaskID = TaskID(claim.ID)
				case "premature completion":
					row.FinishedAt = fixtureTime
				case "false release":
					row.FinishedAt = fixtureTime
					row.Completion = &HarnessCompletion{Outcome: HarnessStartFailed}
					row.CapacityReleased = true
				case "invalid outcome":
					row.FinishedAt = fixtureTime
					row.Completion = &HarnessCompletion{Outcome: HarnessUncertain, Observations: []harness.EventKind{"invented"}}
				}
				change, _, err := harnessWrite(row)
				require(t, err)
				recoveryFixtureWrite(t, db, change)
			}
			_, err = local.GetHarnessExecution(owner, run.ID)
			assertError(t, err, store.ErrCorrupt)
			_, err = local.FinishHarnessExecution(launch, HarnessCompletion{Outcome: HarnessStartFailed})
			assertError(t, err, store.ErrCorrupt)
			_, err = local.CheckRunResourceRemoval(owner, run.ID)
			assertError(t, err, store.ErrCorrupt)
		})
	}
}

func TestHarnessCompletionRejectsUnsupportedObservationsAndArtifacts(t *testing.T) {
	local, db, _, task, claim := runFixture(t)
	owner := task.ProjectID
	run, bundle := readyHarnessRun(t, local, claim)
	_, launch, err := local.RecordHarnessLaunch(owner, run.ID, run.Revision, bundle.Revision, "synthetic", nil)
	require(t, err)
	artifacts, err := OpenArtifacts(local, t.TempDir())
	require(t, err)
	artifact, err := artifacts.CreateArtifact(owner, task.ID, ArtifactDraft{Title: "Unrelated report"}, strings.NewReader("unrelated"))
	require(t, err)
	missing := artifact
	missing.ID = ArtifactID(newID())
	exit, impossible := 0, 256
	unavailable := HarnessOutput{Unavailable: true}
	for _, tc := range []struct {
		name string
		edit func(*HarnessCompletion)
		want error
	}{
		{"invalid status", func(c *HarnessCompletion) { c.Outcome = "approved" }, ErrInvalid},
		{"impossible exit", func(c *HarnessCompletion) { c.ExitCode = &impossible }, ErrInvalid},
		{"missing result", func(c *HarnessCompletion) { c.Outcome = HarnessSucceeded }, ErrInvalid},
		{"workspace proof without continuation", func(c *HarnessCompletion) { c.NativeWorkspaceUnavailable = true }, ErrInvalid},
		{"unobserved result", func(c *HarnessCompletion) {
			c.Outcome, c.Result = HarnessSucceeded, &harness.Result{Status: harness.ResultSuccess}
		}, ErrInvalid},
		{"wrong limit position", func(c *HarnessCompletion) { c.Observations = []harness.EventKind{harness.EventLimit} }, ErrInvalid},
		{"unknown normalized kind", func(c *HarnessCompletion) { c.Observations = []harness.EventKind{"approval"} }, ErrInvalid},
		{"no output disposition", func(c *HarnessCompletion) { c.Stdout = HarnessOutput{} }, ErrInvalid},
		{"unavailable ref", func(c *HarnessCompletion) { c.Stdout.Artifact = &artifact }, ErrInvalid},
		{"unrelated artifact", func(c *HarnessCompletion) { c.Stdout = HarnessOutput{Artifact: &artifact} }, ErrInvalid},
		{"missing artifact", func(c *HarnessCompletion) { c.Stdout = HarnessOutput{Artifact: &missing} }, ErrNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			completion := HarnessCompletion{Outcome: HarnessMissingResult, ExitCode: &exit, Stdout: unavailable, Stderr: unavailable}
			tc.edit(&completion)
			before := inboxEvents(t, db)
			_, err := local.FinishHarnessExecution(launch, completion)
			assertError(t, err, tc.want)
			assertEqual(t, inboxEvents(t, db), before)
		})
	}
	unknown := HarnessCompletion{Outcome: HarnessUncertain, Stdout: unavailable, Stderr: unavailable}
	row, err := local.FinishHarnessExecution(launch, unknown)
	require(t, err)
	assertEqual(t, row.CapacityReleased, false)
}

func TestHarnessStrayAttemptBlocksPreparationAndRemoval(t *testing.T) {
	local, db, ledger, task, claim := runFixture(t)
	owner := task.ProjectID
	run, bundle := readyHarnessRun(t, local, claim)
	change, _, err := harnessWrite(newHarnessExecution(run, bundle.Revision))
	require(t, err)
	recoveryFixtureWrite(t, db, change)
	before := inboxEvents(t, db)
	_, grant, err := local.RecordHarnessLaunch(owner, run.ID, run.Revision, bundle.Revision, "synthetic", nil)
	assertError(t, err, store.ErrCorrupt)
	assertEqual(t, grant, HarnessLaunch{})
	_, err = local.CheckRunResourceRemoval(owner, run.ID)
	assertError(t, err, store.ErrCorrupt)
	assertEqual(t, inboxEvents(t, db), before)

	change.Delete = true
	recoveryFixtureWrite(t, db, change, store.Change{Namespace: runNamespace(owner), Key: string(run.ID), Value: []byte("{}")})
	_, err = ledger.Release(owner, claim.ID, claim.Revision, "unverified")
	assertError(t, err, store.ErrCorrupt)
	_, err = local.CheckRunResourceRemoval(owner, run.ID)
	assertError(t, err, store.ErrCorrupt)
	active, err := ledger.ActiveForTask(owner, task.ID)
	require(t, err)
	assertEqual(t, active, claim)
}
