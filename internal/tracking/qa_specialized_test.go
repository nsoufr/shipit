package tracking

import (
	json "encoding/json/v2"
	"strings"
	"testing"

	"github.com/contribyard/shipit/internal/harness"
	"github.com/contribyard/shipit/internal/store"
)

func (f qaLedger) finishSpecializedFixture(t *testing.T, spec QABaselineSpec, claim Reservation, facets QAFacets) (Run, QAStageRef) {
	t.Helper()
	run, err := f.local.BindQABaseline(claim, spec)
	require(t, err)
	bundle := f.readySpecialized(t, run)
	intended, grant, err := f.local.RecordHarnessLaunch(run.ProjectID, run.ID, run.Revision, bundle.Revision, "codex", nil)
	require(t, err)
	_, replay, err := f.local.RecordLaunchIntent(run.ProjectID, run.ID, intended.Revision, nil)
	require(t, err)
	assertEqual(t, replay, false)
	code := 0
	_, err = f.local.FinishHarnessExecution(grant, HarnessCompletion{Outcome: HarnessSucceeded, ExitCode: &code,
		Observations: []harness.EventKind{harness.EventResult}, Stdout: HarnessOutput{Unavailable: true}, Stderr: HarnessOutput{Unavailable: true},
		Result: &harness.Result{Status: harness.ResultSuccess, Continuation: harness.Continuation{SessionID: nativeFixtureID}}})
	require(t, err)
	artifact, err := f.artifacts.WriteQABaselineEvidence(intended, []byte("pinned fixture evidence"))
	require(t, err)
	ref := InboxArtifactRef{ID: artifact.ID, Version: 1}
	require(t, f.local.FinishQABaseline(run.ProjectID, run.ID, QABaselineResult{Outcome: QACorrectnessPass, Report: ref, RequiredFacets: facets}))
	return intended, QAStageRef{Run: run.ID, Report: ref}
}

func (f qaLedger) readySpecialized(t *testing.T, run Run) RunResources {
	t.Helper()
	spec := resourceFixtureSpec()
	spec.CommonDir, spec.Commit, spec.Shared = f.spec.Repository.CommonDir, f.spec.Subject.Head.SHA, nil
	bundle, err := f.local.BeginRunResources(run.ProjectID, run.ID, spec)
	require(t, err)
	bundle, err = f.local.AdvanceRunResources(run.ProjectID, run.ID, bundle.Revision, ResourcesReady, resourceFixtureProof())
	require(t, err)
	return bundle
}

func (f qaLedger) specializedFixture(t *testing.T) (QABaselineSpec, Run) {
	t.Helper()
	spec, _ := f.completeBaseline(t)
	review, ref := f.finishSpecializedFixture(t, spec, f.reserveCorrectness(t), 0)
	spec.Specialized = QASpecializedSpec{Kind: QAApplicability, Correctness: ref}
	return spec, review
}

func (f qaLedger) reserveSpecialized(t *testing.T, kind QASpecializedKind) Reservation {
	t.Helper()
	claim, ok, err := f.ledger.SelectQAProcedures(f.task.ProjectID, nil, func(task Task, stage QASpecializedKind) error {
		assertEqual(t, task.ID, f.task.ID)
		assertEqual(t, stage, kind)
		return nil
	})
	require(t, err)
	if !ok || claim.QACorrectness || claim.QASpecialized != kind {
		t.Fatalf("invalid specialized QA reservation: %+v", claim)
	}
	return claim
}

func TestQASpecializedAdmissionFences(t *testing.T) {
	for _, scenario := range []string{"old selector", "native exclusion", "pause", "capacity", "dependency", "ready peer",
		"lost index CAS", "pending new head", "damaged pending index", "damaged running index", "wrong baseline", "invalid mask"} {
		t.Run(scenario, func(t *testing.T) {
			f := newQALedger(t)
			owner := f.task.ProjectID
			spec, review := f.specializedFixture(t)
			running, err := f.local.GetTask(owner, f.task.ID)
			require(t, err)
			reject := func(want error) {
				t.Helper()
				_, admitted, err := f.ledger.SelectQAProcedures(owner, nil, func(Task, QASpecializedKind) error {
					t.Fatal("unavailable specialized stage reached preparation")
					return nil
				})
				assertError(t, err, want)
				assertEqual(t, admitted, false)
			}
			switch scenario {
			case "old selector":
				_, ok, err := f.ledger.SelectQA(owner, nil, nil)
				require(t, err)
				assertEqual(t, ok, false)
			case "native exclusion":
				target, _, err := f.local.FindNativeTarget(owner, running.ID, review.ID)
				require(t, err)
				hold, err := f.local.RecordNativeLaunch(target, review.ID)
				require(t, err)
				reject(nil)
				_, err = f.local.FinishNativeSession(hold, NativeStartFailed, nil)
				require(t, err)
			case "pause":
				claim := f.reserveSpecialized(t, QAApplicability)
				run, err := f.local.BindQABaseline(claim, spec)
				require(t, err)
				_, _, err = f.local.FindNativeTarget(owner, running.ID, review.ID)
				assertError(t, err, ErrNativeBusy)
				_, err = f.local.PauseProjectExecution(owner, 1, "operator")
				require(t, err)
				bundle := f.readySpecialized(t, run)
				_, _, err = f.local.RecordHarnessLaunch(owner, run.ID, run.Revision, bundle.Revision, "codex", nil)
				assertError(t, err, ErrConflict)
				require(t, f.local.FinishQABaseline(owner, run.ID, QABaselineResult{Outcome: QABaselineDeferred}))
				reject(nil)
				_, err = f.local.EnableProjectExecution(owner, 2, "operator")
				require(t, err)
			case "capacity":
				f.ledger = f.local.Reservations(reservationSettings(t, `{"version":1,"global_concurrency":1}`))
				claim := takeReservation(t, f.ledger, createTask(t, f.local, owner))
				reject(ErrReservationCapacity)
				_, err = f.ledger.Release(owner, claim.ID, claim.Revision, "operator")
				require(t, err)
			case "dependency":
				prerequisite := createTask(t, f.local, owner)
				require(t, f.local.AddDependency(owner, running.ID, prerequisite.ID))
				reject(nil)
				require(t, f.local.RemoveDependency(owner, running.ID, prerequisite.ID))
			case "ready peer":
				running, err = f.local.UpdateTask(owner, running.ID, running.Revision, TaskDraft{Title: running.Title, Priority: P2})
				require(t, err)
				peer, err := f.local.CreateExternalReview(owner, NewTask{Title: "Ready peer", Priority: P4}, PRRevision{Identity: "fixture/qa#2", Revision: running.PR.Revision})
				require(t, err)
				var candidates []TaskID
				claim, ok, err := f.ledger.SelectQAProcedures(owner, nil, func(task Task, kind QASpecializedKind) error {
					candidates = append(candidates, task.ID)
					if task.ID == running.ID {
						assertEqual(t, kind, QAApplicability)
						return ErrQATaskPrerequisite
					}
					assertEqual(t, kind, "")
					return nil
				})
				require(t, err)
				if !ok || claim.TaskID != peer.ID || len(candidates) != 2 || candidates[0] != running.ID {
					t.Fatalf("unavailable preferred procedure starved ready peer: %+v %v", claim, candidates)
				}
			case "lost index CAS":
				key := buildIndexKey(owner, running.ID)
				_, ok, err := f.ledger.SelectQAProcedures(owner, nil, func(Task, QASpecializedKind) error {
					replaceEligibilityRow(t, f.db, QAApplicability.namespace()+".latest", key, []byte("changed"))
					return nil
				})
				assertEqual(t, ok, false)
				assertError(t, err, ErrConflict)
				replaceEligibilityRow(t, f.db, QAApplicability.namespace()+".latest", key, nil)
			case "pending new head", "damaged pending index":
				claim := f.reserveSpecialized(t, QAApplicability)
				run, err := f.local.BindQABaseline(claim, spec)
				require(t, err)
				newPR := running.PR
				newPR.Revision = strings.Repeat("b", 40)
				next, err := f.local.UpdatePRRevision(owner, running.ID, running.Revision, newPR)
				require(t, err)
				_, err = f.ledger.Release(owner, claim.ID, claim.Revision, "fixture")
				require(t, err)
				if scenario == "damaged pending index" {
					replaceEligibilityRow(t, f.db, QAApplicability.namespace()+".latest", buildIndexKey(owner, running.ID), []byte("damaged"))
					reject(store.ErrCorrupt)
					return
				}
				reject(nil)
				require(t, f.local.FinishQABaseline(owner, run.ID, QABaselineResult{Outcome: QABaselineIncomplete, Message: "Interrupted old subject"}))
				current, err := f.local.GetTask(owner, running.ID)
				require(t, err)
				assertEqual(t, current, next)
				_, ok, err := f.ledger.SelectQA(owner, nil, nil)
				require(t, err)
				assertEqual(t, ok, true)
				return
			case "damaged running index":
				replaceEligibilityRow(t, f.db, QAApplicability.namespace()+".latest", buildIndexKey(owner, running.ID), []byte("damaged"))
				reject(store.ErrCorrupt)
				_, _, err = f.local.FindNativeTarget(owner, running.ID, review.ID)
				assertError(t, err, store.ErrCorrupt)
				return
			case "wrong baseline":
				claim := f.reserveSpecialized(t, QAApplicability)
				bad := spec
				bad.BaselineRun = RunID("run_" + strings.Repeat("b", 32))
				_, err := f.local.BindQABaseline(claim, bad)
				assertError(t, err, ErrConflict)
				_, err = f.ledger.Release(owner, claim.ID, claim.Revision, "fixture")
				require(t, err)
			case "invalid mask":
				run := QABaseline{QABaselineSpec: spec, ProjectID: owner, TaskID: running.ID,
					RunID: RunID("run_" + strings.Repeat("b", 32))}
				run.RequiredFacets = 255
				_, _, err := writeQABaseline(run)
				assertError(t, err, ErrInvalid)
			}
			f.reserveSpecialized(t, QAApplicability)
		})
	}
}

func TestQASpecializedPinHistoryAndRecovery(t *testing.T) {
	f := newQALedger(t)
	owner := f.task.ProjectID
	spec, _ := f.specializedFixture(t)
	taskBefore, err := f.local.GetTask(owner, f.task.ID)
	require(t, err)
	_, err = f.local.TransitionTask(owner, f.task.ID, taskBefore.Revision, failQASpecialized, taskBefore.PR)
	assertError(t, err, ErrInvalid)
	_, err = f.local.ListQASpecialized("unknown", PageRequest{})
	assertError(t, err, ErrInvalid)
	_, err = f.local.LatestQASpecialized(owner, f.task.ID, "unknown")
	assertError(t, err, ErrInvalid)
	claim := f.reserveSpecialized(t, QAApplicability)
	bad := spec
	bad.Specialized.Kind = QAAPI
	_, err = f.local.BindQABaseline(claim, bad)
	assertError(t, err, ErrConflict)
	_, err = f.local.BindRun(owner, claim.ID, claim.Revision)
	assertError(t, err, ErrConflict)
	bad = spec
	bad.Specialized.Correctness.Report.ID = ArtifactID(strings.Repeat("b", 32))
	_, err = f.local.BindQABaseline(claim, bad)
	assertError(t, err, ErrConflict)
	app, ref := f.finishSpecializedFixture(t, spec, claim, QAFacetUI)
	spec.Specialized.Kind, spec.Specialized.Applicability = QAUIPlan, ref
	_, plan := f.finishSpecializedFixture(t, spec, f.reserveSpecialized(t, QAUIPlan), 0)
	spec.Specialized.Kind, spec.Specialized.UIPlan = QAUIExecute, plan
	claim = f.reserveSpecialized(t, QAUIExecute)
	bad = spec
	bad.Specialized.UIPlan.Report.ID = ArtifactID(app.ClaimID)
	_, err = f.local.BindQABaseline(claim, bad)
	assertError(t, err, ErrConflict)
	run, err := f.local.BindQABaseline(claim, spec)
	require(t, err)
	same, err := f.local.BindQABaseline(claim, spec)
	require(t, err)
	assertEqual(t, same, run)
	_, err = f.local.BindQABaseline(claim, bad)
	assertError(t, err, ErrConflict)
	bundle := f.readySpecialized(t, run)
	_, _, err = f.local.RecordHarnessLaunch(owner, run.ID, run.Revision, bundle.Revision, "codex", nil)
	require(t, err)
	require(t, f.local.RecoverInterruptedExecutions(t.Context()))
	for range 2 {
		require(t, f.local.FinishQABaseline(owner, run.ID, QABaselineResult{Outcome: QABaselineIncomplete, Message: "Unknown process stop"}))
	}
	active, err := f.ledger.ActiveForTask(owner, f.task.ID)
	require(t, err)
	assertEqual(t, active, claim)
	assertError(t, f.local.CheckRunResourceRemoval(owner, run.ID), ErrConflict)
	rows, err := f.local.ListQASpecialized(QAUIExecute, PageRequest{})
	require(t, err)
	if len(rows.Items) != 1 || rows.Items[0].Outcome != "" {
		t.Fatalf("uncertain execution lost durable pending evidence: %+v", rows)
	}
	task, err := f.local.GetTask(owner, f.task.ID)
	require(t, err)
	assertEqual(t, task.Status, StatusRunning)
}

func TestQASpecializedRejectsDamagedPurposes(t *testing.T) {
	for _, fault := range []string{"claim mixed", "claim unknown", "wrong stage row", "run mixed", "run unknown", "run adapter",
		"run wrong subject", "run decision", "run without dependency", "dependency missing artifact", "broken baseline index", "wrong latest at launch"} {
		t.Run(fault, func(t *testing.T) {
			f := newQALedger(t)
			owner := f.task.ProjectID
			spec, review := f.specializedFixture(t)
			claim := f.reserveSpecialized(t, QAApplicability)
			run, err := f.local.BindQABaseline(claim, spec)
			require(t, err)
			bundle := f.readySpecialized(t, run)
			switch fault {
			case "claim mixed", "claim unknown":
				if fault == "claim mixed" {
					claim.QACorrectness = true
				} else {
					claim.QASpecialized = "unknown"
				}
				data, err := json.Marshal(reservationRecord{Kind: "reserved", Reservation: claim})
				require(t, err)
				replaceEligibilityRow(t, f.db, reservationNamespace(owner), string(claim.ID), data)
			case "wrong stage row", "run wrong subject", "run decision", "run without dependency":
				row, err := readRunQAStage(f.db, run)
				require(t, err)
				switch fault {
				case "wrong stage row":
					row.Specialized.Kind = QAUIPlan
				case "run wrong subject":
					row.Subject.Head.SHA = strings.Repeat("d", 40)
				case "run decision":
					row.DecisionVersion++
				case "run without dependency":
					row.Specialized.Correctness.Run = RunID("run_" + strings.Repeat("e", 32))
				}
				body, err := json.Marshal(row)
				require(t, err)
				replaceEligibilityRow(t, f.db, QAApplicability.namespace(), string(run.ID), body)
			case "run mixed", "run unknown", "run adapter":
				if fault == "run mixed" {
					run.QABaseline = true
				} else if fault == "run unknown" {
					run.QASpecialized = "unknown"
				} else {
					run.HarnessAdapter = "claude"
				}
				body, err := json.Marshal(runRecord{Kind: run.State, Run: run})
				require(t, err)
				replaceEligibilityRow(t, f.db, runNamespace(owner), string(run.ID), body)
			case "dependency missing artifact":
				replaceEligibilityRow(t, f.db, artifactVersionNamespace(owner, f.task.ID, ArtifactID(review.ClaimID)), versionKey(1), nil)
			case "broken baseline index":
				replaceEligibilityRow(t, f.db, qaBaselineIndex, buildIndexKey(owner, f.task.ID), []byte("bad"))
			case "wrong latest at launch":
				replaceEligibilityRow(t, f.db, QAApplicability.namespace()+".latest", buildIndexKey(owner, f.task.ID), nil)
			}
			_, _, err = f.local.RecordHarnessLaunch(owner, run.ID, run.Revision, bundle.Revision, "codex", nil)
			if fault == "wrong latest at launch" {
				assertError(t, err, ErrConflict)
			} else if err == nil {
				t.Fatal("damaged stage or dependency granted launch")
			}
		})
	}
}

func TestQASpecializedRejectsStaleDependenciesAtBinding(t *testing.T) {
	for _, fault := range []string{"baseline index", "completed competitor", "prerequisite run", "not required",
		"no matching successful baseline", "no passed correctness", "partial spec without kind", "malformed stage key", "stale pending facet on queued task"} {
		t.Run(fault, func(t *testing.T) {
			f := newQALedger(t)
			owner := f.task.ProjectID
			if fault == "no matching successful baseline" || fault == "partial spec without kind" {
				if fault == "partial spec without kind" {
					claim, ok, err := f.ledger.SelectQABaseline(owner, nil, nil)
					require(t, err)
					assertEqual(t, ok, true)
					f.spec.Specialized.Correctness = QAStageRef{Run: RunID("run_" + strings.Repeat("e", 32))}
					_, err = f.local.BindQABaseline(claim, f.spec)
					assertError(t, err, ErrConflict)
					return
				}
				_, err := f.local.TransitionTask(owner, f.task.ID, f.task.Revision, StartQA, f.task.PR)
				require(t, err)
				_, ok, err := f.ledger.SelectQAProcedures(owner, nil, func(Task, QASpecializedKind) error {
					t.Fatal("lacking baseline should never reach preparation")
					return nil
				})
				require(t, err)
				assertEqual(t, ok, false)
				return
			}
			if fault == "no passed correctness" {
				spec, _ := f.completeBaseline(t)
				claim := f.reserveCorrectness(t)
				run, err := f.local.BindQABaseline(claim, spec)
				require(t, err)
				_, err = f.ledger.Release(owner, claim.ID, claim.Revision, "fixture")
				require(t, err)
				_, admitted, err := f.ledger.SelectQAProcedures(owner, nil, func(Task, QASpecializedKind) error {
					t.Fatal("lacking passed correctness should never reach preparation")
					return nil
				})
				require(t, err)
				assertEqual(t, admitted, false)
				_, err = f.local.GetRun(owner, run.ID)
				require(t, err)
				return
			}
			spec, review := f.specializedFixture(t)
			if fault == "malformed stage key" {
				replaceEligibilityRow(t, f.db, QAApplicability.namespace(), "bad-run-key", []byte("{}"))
				_, err := f.local.ListQASpecialized(QAApplicability, PageRequest{Cursor: QAApplicability.namespace() + ":bad-run-key"})
				assertError(t, err, ErrInvalid)
				_, err = f.local.ListQASpecialized(QAApplicability, PageRequest{})
				assertError(t, err, store.ErrCorrupt)
				return
			}
			claim := f.reserveSpecialized(t, QAApplicability)
			key := buildIndexKey(owner, f.task.ID)
			switch fault {
			case "baseline index":
				replaceEligibilityRow(t, f.db, qaBaselineIndex, key, []byte("damaged"))
			case "completed competitor":
				run, err := f.local.BindQABaseline(claim, spec)
				require(t, err)
				_, err = f.ledger.Release(owner, claim.ID, claim.Revision, "fixture")
				require(t, err)
				row, err := readRunQAStage(f.db, run)
				require(t, err)
				row.Outcome = QABaselineIncomplete
				change, _, err := writeQABaseline(row)
				require(t, err)
				replaceEligibilityRow(t, f.db, change.Namespace, change.Key, change.Value)
				_, ok, err := f.ledger.SelectQAProcedures(owner, nil, func(Task, QASpecializedKind) error {
					t.Fatal("prior incomplete result must wait for a human decision")
					return nil
				})
				require(t, err)
				assertEqual(t, ok, false)
				// A separate reservation's stale preparation sees the same
				// terminal row even when it had an earlier eligibility snapshot.
				task, err := f.local.GetTask(owner, f.task.ID)
				require(t, err)
				row.RunID = RunID("run_" + strings.Repeat("e", 32))
				assertError(t, bindSpecializedQA(f.db, task, row), ErrConflict)
				return
			case "prerequisite run":
				replaceEligibilityRow(t, f.db, runNamespace(owner), string(review.ID), nil)
			case "not required":
				_, ref := f.finishSpecializedFixture(t, spec, claim, QAFacetUI)
				spec.Specialized.Kind, spec.Specialized.Applicability = QAUIPlan, ref
				claim = f.reserveSpecialized(t, QAUIPlan)
				row, err := f.local.LatestQASpecialized(owner, f.task.ID, QAApplicability)
				require(t, err)
				row.RequiredFacets = 0
				change, _, err := writeQABaseline(row)
				require(t, err)
				replaceEligibilityRow(t, f.db, change.Namespace, change.Key, change.Value)
				stage := QABaseline{QABaselineSpec: spec, ProjectID: owner, TaskID: f.task.ID, RunID: runIDForClaim(claim.ID)}
				assertError(t, checkSpecializedDependencies(f.db, stage, false), ErrConflict)
			case "stale pending facet on queued task":
				_, err := f.local.BindQABaseline(claim, spec)
				require(t, err)
				task, err := f.local.GetTask(owner, f.task.ID)
				require(t, err)
				link := task.PR
				link.Revision = strings.Repeat("b", 40)
				task, err = f.local.UpdatePRRevision(owner, task.ID, task.Revision, link)
				require(t, err)
				_, err = f.ledger.Release(owner, claim.ID, claim.Revision, "fixture")
				require(t, err)
				spec = f.spec
				spec.Subject.Head.SHA = link.Revision
				claim = takeReservation(t, f.ledger, task)
			}
			_, err := f.local.BindQABaseline(claim, spec)
			if err == nil {
				t.Fatal("stale, missing or no longer required dependency admitted a specialized stage")
			}
		})
	}
}
