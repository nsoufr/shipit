package tracking

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/harness"
	"github.com/contribyard/shipit/internal/scm"
	"github.com/contribyard/shipit/internal/store"
)

type qaLedger struct {
	local     *Local
	db        *store.Store
	artifacts *Artifacts
	task      Task
	ledger    *Reservations
	spec      QABaselineSpec
}

func newQALedger(t *testing.T) qaLedger {
	t.Helper()
	local, db, artifacts, repository, base, _ := repositoryHandoffFixture(t)
	repo := scm.Repository{Owner: "fixture", Name: "qa", ID: 7}
	spec := QABaselineSpec{Route: config.Route{Harness: config.Codex, Model: "qa"}, Repository: repository,
		Subject: QAPullSubject{Pull: scm.PullRequest{Repository: repo, Number: 1}, ID: 8,
			Head: scm.PublicationRevision{Repository: repo, Branch: "candidate", SHA: strings.Repeat("a", 40)},
			Base: scm.PublicationRevision{Repository: repo, Branch: "main", SHA: base}}}
	owner := repository.ProjectID
	task, err := local.CreateExternalReview(owner, NewTask{Title: "Baseline fixture"}, spec.Subject.revision())
	require(t, err)
	enableEligibilityProject(t, local, owner)
	return qaLedger{local, db, artifacts, task, local.Reservations(reservationSettings(t, "")), spec}
}

func (f qaLedger) bind(t *testing.T) (Reservation, Run) {
	t.Helper()
	claim, ok, err := f.ledger.SelectQABaseline(f.task.ProjectID, nil, nil)
	require(t, err)
	assertEqual(t, ok, true)
	run, err := f.local.BindQABaseline(claim, f.spec)
	require(t, err)
	return claim, run
}

func (f qaLedger) ready(t *testing.T, run Run, commit string) RunResources {
	t.Helper()
	spec := resourceFixtureSpec()
	spec.CommonDir, spec.Commit = f.spec.Repository.CommonDir, commit
	bundle, err := f.local.BeginRunResources(run.ProjectID, run.ID, spec)
	require(t, err)
	bundle, err = f.local.AdvanceRunResources(run.ProjectID, run.ID, bundle.Revision, ResourcesReady, resourceFixtureProof())
	require(t, err)
	return bundle
}

func TestQABaselineLedgerPreservesInterruptedClaimAndFences(t *testing.T) {
	f := newQALedger(t)
	owner := f.task.ProjectID
	claim, run := f.bind(t)
	replay, err := f.local.BindQABaseline(claim, f.spec)
	require(t, err)
	assertEqual(t, replay, run)
	changed := f.spec
	changed.Route.Model = "replacement"
	_, err = f.local.BindQABaseline(claim, changed)
	assertError(t, err, ErrConflict)
	_, err = f.local.BindRun(owner, claim.ID, claim.Revision)
	assertError(t, err, ErrConflict)
	_, err = f.local.TransitionTask(owner, f.task.ID, f.task.Revision, StartQA, f.task.PR)
	assertError(t, err, ErrConflict)
	_, _, err = f.local.FindNativeTarget(owner, f.task.ID, run.ID)
	assertError(t, err, ErrNativeBusy)
	bundle := f.ready(t, run, f.spec.Subject.Head.SHA)
	_, grant, err := f.local.RecordLaunchIntent(owner, run.ID, run.Revision, nil)
	assertError(t, err, ErrConflict)
	assertEqual(t, grant, false)
	_, _, err = f.local.RecordHarnessLaunch(owner, run.ID, run.Revision, bundle.Revision, "claude", nil)
	assertError(t, err, ErrConflict)
	_, _, err = f.local.RecordHarnessLaunch(owner, run.ID, run.Revision, bundle.Revision, "codex", nil)
	require(t, err)
	require(t, f.local.RecoverInterruptedExecutions(t.Context()))
	require(t, f.local.FinishQABaseline(owner, run.ID, QABaselineResult{Outcome: QABaselineIncomplete, Message: "Interrupted"}))
	require(t, f.local.FinishQABaseline(owner, run.ID, QABaselineResult{Outcome: QABaselineIncomplete, Message: "Interrupted"}))
	stage, err := readQABaseline(f.db, owner, run.ID)
	require(t, err)
	assertEqual(t, stage.Outcome, "")
	active, err := f.ledger.ActiveForTask(owner, f.task.ID)
	require(t, err)
	assertEqual(t, active, claim)
	require(t, f.local.RecoverInterruptedExecutions(t.Context()))
	assertError(t, f.local.CheckRunResourceRemoval(owner, run.ID), ErrConflict)
	_, err = f.ledger.Release(owner, claim.ID, claim.Revision, "Unverified operator")
	assertError(t, err, ErrConflict)
	entries, err := f.local.ListInboxEntries(owner, InboxFilter{}, PageRequest{})
	require(t, err)
	if len(entries.Items) != 1 || entries.Items[0].Kind != InboxInterruptedRun || entries.Items[0].TaskID != f.task.ID {
		t.Fatalf("interrupted attempt lost one inbox identity: %+v", entries)
	}
}

func TestQABaselineDefersBeforeLaunchAndRetriesOnlyOnNewAuthorization(t *testing.T) {
	f := newQALedger(t)
	owner := f.task.ProjectID
	_, deferred := f.bind(t)
	require(t, f.local.FinishQABaseline(owner, deferred.ID, QABaselineResult{Outcome: QABaselineDeferred}))
	_, err := f.ledger.ActiveForTask(owner, f.task.ID)
	assertError(t, err, ErrNotFound)
	_, failed := f.bind(t)
	assertError(t, f.local.FinishQABaseline(owner, failed.ID, QABaselineResult{Outcome: QABaselineSucceeded}), ErrConflict)
	assertError(t, f.local.FinishQABaseline(owner, failed.ID, QABaselineResult{}), ErrInvalid)
	require(t, f.local.FinishQABaseline(owner, failed.ID, QABaselineResult{Outcome: QABaselineIncomplete, Message: "Git failed before launch"}))
	task, err := f.local.GetTask(owner, f.task.ID)
	require(t, err)
	assertEqual(t, task.Status, StatusFailed)
	_, admitted, err := f.ledger.SelectQABaseline(owner, nil, nil)
	require(t, err)
	assertEqual(t, admitted, false)
	task, _, err = f.local.RecordHumanDecision(owner, task.ID, task.Revision, DecisionInput{Action: RetryQA, Actor: "Human", PR: task.PR})
	require(t, err)
	assertEqual(t, task.Status, StatusQueued)
	f.spec.DecisionVersion = task.DecisionVersion
	_, retried := f.bind(t)
	if retried.ID == failed.ID || retried.DecisionVersion == failed.DecisionVersion || retried.PR != failed.PR {
		t.Fatalf("explicit same-head retry did not create exact fresh attempt: %+v and %+v", failed, retried)
	}
	bundle := f.ready(t, retried, strings.Repeat("d", 40))
	_, _, err = f.local.RecordHarnessLaunch(owner, retried.ID, retried.Revision, bundle.Revision, "codex", nil)
	assertError(t, err, ErrConflict)
}

func TestQABaselineSafeguardsLegacyNativeHoldAndDetectsReusedSession(t *testing.T) {
	f := newQALedger(t)
	owner := f.task.ProjectID
	claim := takeReservation(t, f.ledger, f.task)
	older := finishNativeBatchFixture(t, f.local, claim)
	hold, err := f.local.RecordNativeLaunch(older, older.RunID)
	require(t, err)
	_, ok, err := f.ledger.SelectQABaseline(owner, nil, nil)
	require(t, err)
	assertEqual(t, ok, false)
	claim = takeReservation(t, f.ledger, f.task)
	run, err := f.local.BindQABaseline(claim, f.spec)
	require(t, err)
	bundle := f.ready(t, run, f.spec.Subject.Head.SHA)
	_, _, err = f.local.RecordHarnessLaunch(owner, run.ID, run.Revision, bundle.Revision, "codex", nil)
	assertError(t, err, ErrConflict)
	_, err = f.local.FinishNativeSession(hold, NativeStartFailed, nil)
	require(t, err)
	intended, grant, err := f.local.RecordHarnessLaunch(owner, run.ID, run.Revision, bundle.Revision, "codex", nil)
	require(t, err)
	assertError(t, f.local.CheckFreshQASession(intended, "invalid"), ErrNativeInvalid)
	assertError(t, f.local.CheckFreshQASession(intended, nativeFixtureID), ErrNativeBusy)
	require(t, f.local.CheckFreshQASession(intended, "f199a213-81c0-7800-8aa1-bbab2a035a53"))
	code := 0
	_, err = f.local.FinishHarnessExecution(grant, HarnessCompletion{Outcome: HarnessSucceeded, ExitCode: &code,
		Observations: []harness.EventKind{harness.EventResult},
		Stdout:       HarnessOutput{Unavailable: true}, Stderr: HarnessOutput{Unavailable: true},
		Result: &harness.Result{Status: harness.ResultSuccess, Continuation: harness.Continuation{SessionID: "f199a213-81c0-7800-8aa1-bbab2a035a53"}}})
	require(t, err)
	_, _, err = f.local.FindNativeTarget(owner, f.task.ID, older.RunID)
	assertError(t, err, ErrNativeBusy)
	status, err := f.local.GetNativeStatus(owner, f.task.ID)
	require(t, err)
	if len(status.Candidates) != 1 || status.Candidates[0] != older.RunID {
		t.Fatalf("unfinished baseline entered native candidates: %+v", status)
	}
	assertError(t, f.local.CheckRunResourceRemoval(owner, run.ID), ErrConflict)
	artifact, err := f.artifacts.WriteQABaselineEvidence(intended, []byte("retained evidence"))
	require(t, err)
	content, err := f.artifacts.OpenQABaselineEvidence(t.Context(), intended)
	require(t, err)
	require(t, content.Close())
	assertError(t, f.local.FinishQABaseline(owner, run.ID, QABaselineResult{Outcome: QABaselineDeferred}), ErrConflict)
	require(t, f.local.FinishQABaseline(owner, run.ID, QABaselineResult{Outcome: QABaselineSucceeded, Report: InboxArtifactRef{ID: artifact.ID, Version: 1}}))
	require(t, f.local.CheckRunResourceRemoval(owner, run.ID))
	target, _, err := f.local.FindNativeTarget(owner, f.task.ID, run.ID)
	require(t, err)
	assertEqual(t, target.RunID, run.ID)
}

func TestQABaselineLedgerFaultsPreserveSubject(t *testing.T) {
	for _, failure := range []string{"wrong owner", "malformed row", "wrong index", "bad spec", "wrong repository", "duplicate bind", "report ID", "unreadable report", "wrong provenance", "failed process", "clock", "missing run", "invalid outcome", "superseded", "workflow revision", "mismatched run subject", "damaged inbox", "harness record", "generic run", "admission bad baseline index", "admission bad native index", "launch revision bound"} {
		t.Run(failure, func(t *testing.T) {
			f := newQALedger(t)
			owner := f.task.ProjectID
			if failure == "bad spec" || failure == "wrong repository" {
				claim := takeReservation(t, f.ledger, f.task)
				if failure == "bad spec" {
					f.spec.Subject.Head.SHA = "short"
				} else {
					replaceEligibilityRow(t, f.db, projectRepositoryNamespace, string(owner), []byte("/unattributed/repo"))
				}
				_, err := f.local.BindQABaseline(claim, f.spec)
				assertError(t, err, ErrConflict)
				return
			}
			switch failure {
			case "admission bad baseline index", "admission bad native index":
				namespace := qaBaselineIndex
				if failure == "admission bad native index" {
					namespace = nativeAudit
				}
				replaceEligibilityRow(t, f.db, namespace, buildIndexKey(owner, f.task.ID), []byte("{}"))
				_, _, err := f.ledger.SelectQABaseline(owner, nil, nil)
				assertError(t, err, store.ErrCorrupt)
				return
			case "generic run":
				claim := takeReservation(t, f.ledger, f.task)
				run, err := f.local.BindRun(owner, claim.ID, claim.Revision)
				require(t, err)
				assertError(t, f.local.FinishQABaseline(owner, run.ID, QABaselineResult{Outcome: QABaselineIncomplete}), ErrNotFound)
				return
			case "launch revision bound":
				f.task.Revision = ^uint64(0)
				replaceEligibilityTask(t, f.db, f.task)
				_, run := f.bind(t)
				bundle := f.ready(t, run, f.spec.Subject.Head.SHA)
				_, _, err := f.local.RecordHarnessLaunch(owner, run.ID, 1, bundle.Revision, "codex", nil)
				assertError(t, err, ErrConflict)
				return
			}
			claim, run := f.bind(t)
			result := QABaselineResult{Outcome: QABaselineIncomplete, Message: "Fixture failure"}
			var err error
			switch failure {
			case "mismatched run subject":
				row, err := readQABaseline(f.db, owner, run.ID)
				require(t, err)
				row.DecisionVersion++
				raw, err := json.Marshal(row)
				require(t, err)
				replaceEligibilityRow(t, f.db, qaBaselineNamespace, string(run.ID), raw)
				_, err = f.local.GetRun(owner, run.ID)
				assertError(t, err, store.ErrCorrupt)
			case "damaged inbox":
				replaceEligibilityRow(t, f.db, inboxNamespace(owner), string(claim.ID), []byte("{}"))
				assertError(t, f.local.FinishQABaseline(owner, run.ID, result), store.ErrCorrupt)
				active, err := f.ledger.ActiveForTask(owner, f.task.ID)
				require(t, err)
				assertEqual(t, active, claim)
			case "harness record":
				bundle := f.ready(t, run, f.spec.Subject.Head.SHA)
				_, _, err := f.local.RecordHarnessLaunch(owner, run.ID, run.Revision, bundle.Revision, "codex", nil)
				require(t, err)
				replaceEligibilityRow(t, f.db, harnessNamespace(owner), string(run.ID), []byte("{}"))
				assertError(t, f.local.FinishQABaseline(owner, run.ID, result), store.ErrCorrupt)
			case "wrong owner":
				_, err = readQABaseline(f.db, projectID(5), run.ID)
				assertError(t, err, store.ErrCorrupt)
			case "malformed row":
				replaceEligibilityRow(t, f.db, qaBaselineNamespace, string(run.ID), []byte("{}"))
				_, err = readQABaseline(f.db, owner, run.ID)
				assertError(t, err, store.ErrCorrupt)
			case "wrong index":
				replaceEligibilityRow(t, f.db, qaBaselineIndex, buildIndexKey(owner, f.task.ID), []byte("missing"))
				_, err = readLatestQABaseline(f.db, owner, f.task.ID)
				assertError(t, err, store.ErrCorrupt)
			case "duplicate bind":
				require(t, f.local.FinishQABaseline(owner, run.ID, result))
				// An explicit generic reservation on a later queued authorization cannot reuse an unfinished stage.
				_, err = bindQABaselineForFault(f, run, f.task)
				assertError(t, err, ErrConflict)
			case "report ID":
				result.Report = InboxArtifactRef{ID: ArtifactID(run.ClaimID), Version: 2}
				assertError(t, f.local.FinishQABaseline(owner, run.ID, result), ErrConflict)
			case "unreadable report":
				_, err = f.artifacts.OpenQABaselineEvidence(t.Context(), run)
				assertError(t, err, ErrNotFound)
			case "wrong provenance":
				_, err = f.artifacts.WriteBuildEvidence(run, []byte("Build evidence"))
				require(t, err)
				_, err = f.artifacts.OpenQABaselineEvidence(t.Context(), run)
				assertError(t, err, store.ErrCorrupt)
			case "failed process":
				bundle := f.ready(t, run, f.spec.Subject.Head.SHA)
				_, grant, err := f.local.RecordHarnessLaunch(owner, run.ID, run.Revision, bundle.Revision, "codex", nil)
				require(t, err)
				_, err = f.local.FinishHarnessExecution(grant, HarnessCompletion{Outcome: HarnessStartFailed})
				require(t, err)
				assertError(t, f.local.FinishQABaseline(owner, run.ID, QABaselineResult{Outcome: QABaselineSucceeded}), ErrConflict)
				result.Report = InboxArtifactRef{ID: ArtifactID(claim.ID), Version: 1}
				err = f.local.FinishQABaseline(owner, run.ID, result)
				if !errors.Is(err, ErrConflict) && !errors.Is(err, ErrNotFound) {
					t.Fatalf("missing evidence: %v", err)
				}
			case "clock":
				badClock := NewLocal(f.db, func() time.Time { return time.Time{} })
				result.Outcome = QABaselineDeferred
				assertError(t, badClock.FinishQABaseline(owner, run.ID, result), ErrInvalid)
			case "missing run":
				assertError(t, f.local.FinishQABaseline(owner, RunID("run_"+strings.Repeat("0", 32)), result), ErrNotFound)
			case "invalid outcome":
				result.Outcome = "unknown"
				assertError(t, f.local.FinishQABaseline(owner, run.ID, result), ErrInvalid)
			case "superseded":
				pr := f.task.PR
				pr.Revision = strings.Repeat("e", 40)
				task, err := f.local.UpdatePRRevision(owner, f.task.ID, f.task.Revision, pr)
				require(t, err)
				require(t, f.local.FinishQABaseline(owner, run.ID, result))
				current, err := f.local.GetTask(owner, task.ID)
				require(t, err)
				assertEqual(t, current, task)
			case "workflow revision":
				inflated := f.task
				inflated.Revision = ^uint64(0)
				replaceEligibilityTask(t, f.db, inflated)
				err = f.local.FinishQABaseline(owner, run.ID, result)
				if err == nil {
					t.Fatal("overflowed workflow revision accepted")
				}
			}
		})
	}
}

func bindQABaselineForFault(f qaLedger, run Run, task Task) ([]store.Change, error) {
	var changes []store.Change
	err := f.db.ReadRecords(func(view store.RecordView) error {
		var err error
		changes, _, err = bindQABaseline(&eligibilityRecords{view: view}, run, task, f.spec)
		return err
	})
	return changes, err
}

func TestQABaselineReadmitsRecoveredPrerequisiteAndPreservesPriority(t *testing.T) {
	f := newQALedger(t)
	owner := f.task.ProjectID
	add := func(title, identity string, priority Priority) Task {
		t.Helper()
		task, err := f.local.CreateExternalReview(owner, NewTask{Title: title, Priority: priority},
			PRRevision{Identity: identity, Revision: f.task.PR.Revision})
		require(t, err)
		return task
	}
	blocked := add("Temporary outage", "fixture/qa#2", P1)
	peer := add("Ready", "fixture/qa#3", P2)
	var prepared []TaskID
	claim, ok, err := f.ledger.SelectQABaseline(owner, nil, func(task Task) error {
		prepared = append(prepared, task.ID)
		if task.ID == blocked.ID {
			return ErrQATaskPrerequisite
		}
		return nil
	})
	require(t, err)
	assertEqual(t, ok, true)
	assertEqual(t, claim.TaskID, peer.ID)
	if len(prepared) != 2 || prepared[0] != blocked.ID || prepared[1] != peer.ID {
		t.Fatalf("preparation lost priority among runnable tasks: %v", prepared)
	}
	claim, ok, err = f.ledger.SelectQABaseline(owner, nil, nil)
	require(t, err)
	assertEqual(t, ok, true)
	assertEqual(t, claim.TaskID, blocked.ID)
}

func TestQABaselinePeerSkipRespectsPauseAndTaskRevision(t *testing.T) {
	for _, scenario := range []string{"pause while skipping", "subject changed during preparation", "unknown error"} {
		t.Run(scenario, func(t *testing.T) {
			f := newQALedger(t)
			owner := f.task.ProjectID
			blocked, err := f.local.CreateExternalReview(owner, NewTask{Title: "Temporary PR outage", Priority: P1},
				PRRevision{Identity: "fixture/qa#2", Revision: f.task.PR.Revision})
			require(t, err)
			var seen []TaskID
			_, ok, err := f.ledger.SelectQABaseline(owner, nil, func(task Task) error {
				seen = append(seen, task.ID)
				if task.ID == blocked.ID {
					if scenario == "pause while skipping" {
						_, err := f.local.PauseProjectExecution(owner, 1, "Human")
						require(t, err)
					}
					if scenario == "unknown error" {
						return store.ErrCorrupt
					}
					return ErrQATaskPrerequisite
				}
				revision := task.PR
				revision.Revision = strings.Repeat("b", 40)
				_, err := f.local.UpdatePRRevision(owner, task.ID, task.Revision, revision)
				require(t, err)
				return nil
			})
			assertEqual(t, ok, false)
			switch scenario {
			case "pause while skipping":
				require(t, err)
			case "unknown error":
				assertError(t, err, store.ErrCorrupt)
			case "subject changed during preparation":
				assertError(t, err, ErrConflict)
				if len(seen) != 2 || seen[1] != f.task.ID {
					t.Fatalf("ready peer was not prepared: %v", seen)
				}
				return
			}
			if len(seen) != 1 || seen[0] != blocked.ID {
				t.Fatalf("admission prepared a peer despite a project or storage failure: %v", seen)
			}
		})
	}
}
