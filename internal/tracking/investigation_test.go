package tracking

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math"
	"path/filepath"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/harness"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
)

func investigationStoreFixture(t *testing.T) (*Local, *store.Store, Task, Reservation, InvestigationSpec) {
	t.Helper()
	l, db := backendFixture(t)
	common := filepath.Join(t.TempDir(), ".git")
	sum := sha256.Sum256([]byte(common))
	owner := project.ID(hex.EncodeToString(sum[:]))
	createProject(t, l, owner)
	enableEligibilityProject(t, l, owner)
	task := createTask(t, l, owner)
	claim := takeReservation(t, l.Reservations(reservationSettings(t, "")), task)
	spec := InvestigationSpec{Route: config.Route{Harness: config.Codex, Model: "fixture-model"}, CommonDir: common, Commit: resourceFixtureSpec().Commit}
	return l, db, task, claim, spec
}

func investigationWriteFault(t *testing.T, db *store.Store, ns, key string, data any) {
	t.Helper()
	row := store.Change{Namespace: ns, Key: key, Delete: data == nil}
	if data != nil {
		var err error
		row.Value, err = json.Marshal(data)
		require(t, err)
	}
	require(t, db.Write([]store.Change{row}, []store.NewEvent{{Namespace: "fixture", Data: []byte("local receipt fault")}}))
}

func TestInvestigationRejectsContradictoryPurposes(t *testing.T) {
	l, db, _, claim, spec := investigationStoreFixture(t)
	_, err := l.BindInvestigation(claim, InvestigationSpec{})
	assertError(t, err, ErrInvalid)
	unrelated := bindFixtureRun(t, l, claim)
	_, err = l.BindInvestigation(claim, spec)
	assertError(t, err, ErrConflict)
	investigationWriteFault(t, db, investigationNamespace, string(unrelated.ID),
		Investigation{ProjectID: unrelated.ProjectID, RunID: unrelated.ID, InvestigationSpec: spec})
	_, err = l.GetRun(unrelated.ProjectID, unrelated.ID)
	assertError(t, err, store.ErrCorrupt)
}

func TestInvestigationBindsOnlyItsWorkflowPositions(t *testing.T) {
	l, _, task, _, spec := investigationStoreFixture(t)
	qa, err := l.CreateExternalReview(task.ProjectID, NewTask{Title: "Unrelated external QA"}, PRRevision{"pr", "head"})
	require(t, err)
	claim := takeReservation(t, l.Reservations(reservationSettings(t, "")), qa)
	_, err = l.BindInvestigation(claim, spec)
	assertError(t, err, ErrConflict)
	_, err = l.TransitionTask(task.ProjectID, task.ID, task.Revision, failQueuedInvestigation, PRRevision{})
	assertError(t, err, ErrInvalid)
	_, _, known := failQueuedInvestigation.Destination()
	assertEqual(t, known, false)
}

func TestInvestigationRejectsMalformedReceiptRecords(t *testing.T) {
	for _, scenario := range []string{"scope", "schema", "outcome", "absent"} {
		t.Run(scenario, func(t *testing.T) {
			l, db, _, claim, spec := investigationStoreFixture(t)
			run, err := l.BindInvestigation(claim, spec)
			require(t, err)
			row := Investigation{ProjectID: run.ProjectID, RunID: run.ID, InvestigationSpec: spec}
			var value any = row
			switch scenario {
			case "scope":
				row.CommonDir = filepath.Join(t.TempDir(), ".git")
				sum := sha256.Sum256([]byte(row.CommonDir))
				row.ProjectID = project.ID(hex.EncodeToString(sum[:]))
				value = row
			case "schema":
				value = map[string]any{"extra": true}
			case "outcome":
				row.Outcome = "optimistic"
				value = row
			case "absent":
				value = nil
			}
			investigationWriteFault(t, db, investigationNamespace, string(run.ID), value)
			_, err = l.GetRun(run.ProjectID, run.ID)
			assertError(t, err, store.ErrCorrupt)
			err = l.FinishInvestigation(run.ProjectID, run.ID, InvestigationResult{Outcome: InvestigationFailed})
			assertError(t, err, store.ErrCorrupt)
		})
	}
}

func TestInvestigationNeverPublishesAnUnverifiedDisposition(t *testing.T) {
	for _, scenario := range []string{"legacy attempt", "prepared success", "uncertain success", "failed success", "no continuation", "released deferred", "missing artifact", "missing artifact version", "inbox collision", "bad inbox", "invalid time", "oversize time", "ledger exhausted", "task exhausted"} {
		t.Run(scenario, func(t *testing.T) {
			l, db, task, claim, spec := investigationStoreFixture(t)
			if scenario == "legacy attempt" {
				run := bindFixtureRun(t, l, claim)
				err := l.FinishInvestigation(run.ProjectID, run.ID, InvestigationResult{Outcome: InvestigationFailed})
				assertError(t, err, ErrNotFound)
				return
			}
			run, err := l.BindInvestigation(claim, spec)
			require(t, err)
			result := InvestigationResult{Outcome: InvestigationFailed, Message: "Investigation failed", Action: "Inspect the result"}
			want := ErrConflict
			switch scenario {
			case "prepared success":
				result.Outcome = InvestigationHandoff
			case "uncertain success", "failed success", "no continuation", "released deferred":
				resources := resourceFixtureSpec()
				resources.CommonDir = spec.CommonDir
				bundle, err := l.BeginRunResources(task.ProjectID, run.ID, resources)
				require(t, err)
				bundle, err = l.AdvanceRunResources(task.ProjectID, run.ID, bundle.Revision, ResourcesReady, resourceFixtureProof())
				require(t, err)
				_, grant, err := l.RecordHarnessLaunch(task.ProjectID, run.ID, run.Revision, bundle.Revision, "codex", nil)
				require(t, err)
				if scenario != "uncertain success" {
					completion := HarnessCompletion{
						Outcome: HarnessStartFailed,
					}
					if scenario == "no continuation" {
						code := 0
						completion = HarnessCompletion{Outcome: HarnessSucceeded, ExitCode: &code,
							Observations: []harness.EventKind{harness.EventResult}, Result: &harness.Result{Status: harness.ResultSuccess},
							Stdout: HarnessOutput{Unavailable: true}, Stderr: HarnessOutput{Unavailable: true}}
					}
					_, err := l.FinishHarnessExecution(grant, completion)
					require(t, err)
				}
				result.Outcome = InvestigationHandoff
				result.Evidence = []InboxArtifactRef{{ID: ArtifactID(run.ClaimID), Version: 1}}
				if scenario == "released deferred" {
					result.Outcome = InvestigationDeferred
				}
				if scenario == "no continuation" {
					want = ErrNativeMissing
				}
			case "missing artifact", "missing artifact version":
				id := ArtifactID(run.ClaimID)
				result.Evidence = []InboxArtifactRef{{ID: id, Version: 1}}
				if scenario == "missing artifact version" {
					investigationWriteFault(t, db, historyNamespace("artifacts", task.ProjectID, task.ID), string(id), nil)
					require(t, db.Write([]store.Change{{Namespace: historyNamespace("artifacts", task.ProjectID, task.ID), Key: string(id),
						Value: []byte(versionKey(1))}}, []store.NewEvent{{Namespace: "fixture", Data: []byte("missing version")}}))
					want = store.ErrCorrupt
				}
			case "inbox collision":
				entry := InboxEntry{ID: InboxID(claim.ID), ProjectID: run.ProjectID, Revision: 1, CreatedAt: fixtureTime, UpdatedAt: fixtureTime,
					InboxDraft: InboxDraft{Kind: InboxDecision, TaskID: task.ID, Message: "existing", Provenance: Provenance{Source: SourceUnknown}}}
				investigationWriteFault(t, db, inboxNamespace(run.ProjectID), string(claim.ID), entry)
				want = store.ErrCorrupt
			case "bad inbox":
				result.Message = ""
				want = ErrInvalid
			case "invalid time":
				l = NewLocal(db, func() time.Time { return time.Time{} })
				want = ErrInvalid
			case "oversize time":
				l = NewLocal(db, func() time.Time { return time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC) })
				want = ErrInvalid
			case "ledger exhausted":
				investigationWriteFault(t, db, reservationHeadNamespace, reservationHeadKey,
					reservationHead{Active: 1, Generation: math.MaxUint64, UpdatedAt: claim.ReservedAt})
			case "task exhausted":
				task.Revision = math.MaxUint64
				investigationWriteFault(t, db, taskNamespace(task.ProjectID), string(task.ID), task)
				_, _, err := l.investigationTaskWrite(task, failQueuedInvestigation, run.ID)
				assertError(t, err, ErrConflict)
				return
			}
			err = l.FinishInvestigation(run.ProjectID, run.ID, result)
			assertError(t, err, want)
			row, err := readInvestigation(db, run.ProjectID, run.ID)
			require(t, err)
			assertEqual(t, row.Outcome, InvestigationOutcome(""))
		})
	}
}

func TestInvestigationRetryFencesMissingHistory(t *testing.T) {
	for _, scenario := range []string{"missing failure", "missing run", "altered retry", "altered later decision"} {
		t.Run(scenario, func(t *testing.T) {
			l, db, task, claim, spec := investigationStoreFixture(t)
			run, err := l.BindInvestigation(claim, spec)
			require(t, err)
			require(t, l.FinishInvestigation(run.ProjectID, run.ID, InvestigationResult{Outcome: InvestigationFailed, Message: "failed", Action: "inspect"}))
			failed, err := l.GetTask(task.ProjectID, task.ID)
			require(t, err)
			row, err := readInvestigation(db, run.ProjectID, run.ID)
			require(t, err)
			if scenario == "missing run" || scenario == "missing failure" {
				ns := investigationNamespace
				if scenario == "missing run" {
					ns = runNamespace(run.ProjectID)
				}
				investigationWriteFault(t, db, ns, string(run.ID), nil)
				_, _, err = l.RecordHumanDecision(failed.ProjectID, failed.ID, failed.Revision, DecisionInput{Action: ReturnToShaping, Actor: "operator"})
				assertError(t, err, ErrConflict)
				return
			}
			queued, retry, err := l.RecordHumanDecision(failed.ProjectID, failed.ID, failed.Revision, DecisionInput{Action: ReturnToShaping, Actor: "operator"})
			require(t, err)
			if scenario == "altered later decision" {
				_, stop, err := l.RecordHumanDecision(queued.ProjectID, queued.ID, queued.Revision, DecisionInput{Action: Stop, Actor: "operator"})
				require(t, err)
				assertEqual(t, stop.PriorInvestigationRetry, run.ID)
				_, err = l.GetTaskDecision(task.ProjectID, task.ID, stop.Version)
				require(t, err)
			}
			row.RetryVersion = 0
			investigationWriteFault(t, db, investigationNamespace, string(run.ID), row)
			version := retry.Version
			if scenario == "altered later decision" {
				version++
			}
			_, err = l.GetTaskDecision(task.ProjectID, task.ID, version)
			assertError(t, err, store.ErrCorrupt)
		})
	}
}

func TestInvestigationPublicationFencesCompetingTaskWrites(t *testing.T) {
	l, db, task, claim, spec := investigationStoreFixture(t)
	run, err := l.BindInvestigation(claim, spec)
	require(t, err)
	var changes int
	contended := NewLocal(db, func() time.Time {
		p, err := l.GetProject(task.ProjectID)
		require(t, err)
		_, err = l.UpdateProject(task.ProjectID, p.Revision, ProjectDraft{Name: "Concurrent project change", Description: time.Unix(int64(changes), 0).String()})
		require(t, err)
		changes++
		return fixtureTime
	})
	result := InvestigationResult{Outcome: InvestigationFailed, Message: "Inspect the evidence", Action: "Choose next action"}
	assertError(t, contended.FinishInvestigation(task.ProjectID, run.ID, result), ErrConflict)
	if changes < 32 {
		t.Fatalf("fixture produced only %d competing writes", changes)
	}
	_, err = l.GetInboxEntry(task.ProjectID, InboxID(claim.ID))
	assertError(t, err, ErrNotFound)
	require(t, l.FinishInvestigation(task.ProjectID, run.ID, result))
}

func TestInvestigationPublicationFailsWithOutOfRangeJournalTime(t *testing.T) {
	l, db, _, claim, spec := investigationStoreFixture(t)
	run, err := l.BindInvestigation(claim, spec)
	require(t, err)
	var times int
	future := time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC)
	clock := NewLocal(db, func() time.Time {
		times++
		if times == 1 {
			return fixtureTime
		}
		return future
	})
	err = clock.FinishInvestigation(run.ProjectID, run.ID, InvestigationResult{
		Outcome: InvestigationFailed, Message: "Inspect the failed run", Action: "Choose",
	})
	if err == nil {
		t.Fatal("out-of-range workflow timestamp was published")
	}
	_, err = l.GetInboxEntry(run.ProjectID, InboxID(claim.ID))
	assertError(t, err, ErrNotFound)
	_, _, err = investigationInbox(investigationPublication{run: run, result: InvestigationResult{Outcome: InvestigationInterrupted}}, future)
	if err == nil {
		t.Fatal("out-of-range recovery timestamp was accepted")
	}
}

func TestInvestigationProofCannotBeInventedByDecisionHistory(t *testing.T) {
	l, _, task, claim, spec := investigationStoreFixture(t)
	run, err := l.BindInvestigation(claim, spec)
	require(t, err)
	invalidTask := task
	invalidTask.InvestigationFailure = run.ID
	assertEqual(t, invalidTask.Valid(), false)
	require(t, l.FinishInvestigation(run.ProjectID, run.ID, InvestigationResult{Outcome: InvestigationFailed, Message: "failed", Action: "inspect"}))
	failed, err := l.GetTask(task.ProjectID, task.ID)
	require(t, err)
	queued, decision, err := l.RecordHumanDecision(failed.ProjectID, failed.ID, failed.Revision, DecisionInput{Action: ReturnToShaping, Actor: "operator"})
	require(t, err)
	queued.LastInvestigationRetry = ""
	assertEqual(t, decision.ReachesResult(queued), false)
	decision.Version++
	decision.ReviewedRevision = 5
	// The immediately preceding standard release pins a plan. A return
	// from that state must name the plan, regardless of any run ID.
	previous := HumanDecision{Action: Release, Version: 1, ReviewedRevision: 4, Plan: historyPlan}
	assertEqual(t, decision.ReachableAfter(previous), false)
}

func TestInvestigationRejectsBrokenInterruptionProof(t *testing.T) {
	for _, scenario := range []string{"harness missing", "recovery malformed"} {
		t.Run(scenario, func(t *testing.T) {
			l, db, task, claim, spec := investigationStoreFixture(t)
			run, err := l.BindInvestigation(claim, spec)
			require(t, err)
			resources := resourceFixtureSpec()
			resources.CommonDir = spec.CommonDir
			bundle, err := l.BeginRunResources(task.ProjectID, run.ID, resources)
			require(t, err)
			bundle, err = l.AdvanceRunResources(task.ProjectID, run.ID, bundle.Revision, ResourcesReady, resourceFixtureProof())
			require(t, err)
			_, _, err = l.RecordHarnessLaunch(task.ProjectID, run.ID, run.Revision, bundle.Revision, "codex", nil)
			require(t, err)
			if scenario == "harness missing" {
				investigationWriteFault(t, db, harnessNamespace(run.ProjectID), string(run.ID), nil)
			} else {
				investigationWriteFault(t, db, recoveryNamespace, string(claim.ID), map[string]string{"invalid": "receipt"})
			}
			err = l.FinishInvestigation(run.ProjectID, run.ID, InvestigationResult{Outcome: InvestigationInterrupted, Message: "uncertain"})
			assertError(t, err, store.ErrCorrupt)
		})
	}
}
