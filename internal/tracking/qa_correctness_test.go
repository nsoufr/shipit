package tracking

import (
	json "encoding/json/v2"
	"strings"
	"testing"

	"github.com/contribyard/shipit/internal/harness"
	"github.com/contribyard/shipit/internal/store"
)

func (f qaLedger) completeBaseline(t *testing.T) (QABaselineSpec, Run) {
	t.Helper()
	_, run := f.bind(t)
	bundle := f.ready(t, run, f.spec.Subject.Head.SHA)
	intended, grant, err := f.local.RecordHarnessLaunch(run.ProjectID, run.ID, run.Revision, bundle.Revision, "codex", nil)
	require(t, err)
	code := 0
	_, err = f.local.FinishHarnessExecution(grant, HarnessCompletion{Outcome: HarnessSucceeded, ExitCode: &code,
		Observations: []harness.EventKind{harness.EventResult}, Stdout: HarnessOutput{Unavailable: true}, Stderr: HarnessOutput{Unavailable: true},
		Result: &harness.Result{Status: harness.ResultSuccess, Continuation: harness.Continuation{SessionID: nativeFixtureID}}})
	require(t, err)
	artifact, err := f.artifacts.WriteQABaselineEvidence(intended, []byte("original baseline evidence"))
	require(t, err)
	spec := f.spec
	spec.BaselineRun = run.ID
	spec.BaselineReport = InboxArtifactRef{ID: artifact.ID, Version: 1}
	require(t, f.local.FinishQABaseline(run.ProjectID, run.ID, QABaselineResult{Outcome: QABaselineSucceeded, Report: spec.BaselineReport}))
	spec.Route.Model = "correctness-fixture"
	return spec, intended
}

func (f qaLedger) reserveCorrectness(t *testing.T) Reservation {
	t.Helper()
	claim, ok, err := f.ledger.SelectQA(f.task.ProjectID, nil, nil)
	require(t, err)
	if !ok || !claim.QACorrectness || claim.TaskID != f.task.ID {
		t.Fatalf("invalid independent QA claim: %+v", claim)
	}
	return claim
}

func TestQACorrectnessAdmissionFences(t *testing.T) {
	for _, scenario := range []string{"native hold", "pause before launch", "capacity", "dependency", "ready peer"} {
		t.Run(scenario, func(t *testing.T) {
			f := newQALedger(t)
			owner := f.task.ProjectID
			spec, baseline := f.completeBaseline(t)
			running, err := f.local.GetTask(owner, f.task.ID)
			require(t, err)
			_, err = f.ledger.Reserve(owner, running.ID, running.Revision)
			assertError(t, err, ErrConflict)
			_, ok, err := f.ledger.SelectQABaseline(owner, nil, nil)
			require(t, err)
			assertEqual(t, ok, false)
			switch scenario {
			case "native hold":
				target, _, err := f.local.FindNativeTarget(owner, running.ID, baseline.ID)
				require(t, err)
				hold, err := f.local.RecordNativeLaunch(target, baseline.ID)
				require(t, err)
				_, ok, err := f.ledger.SelectQA(owner, nil, nil)
				require(t, err)
				assertEqual(t, ok, false)
				_, err = f.local.FinishNativeSession(hold, NativeStartFailed, nil)
				require(t, err)
			case "pause before launch":
				claim := f.reserveCorrectness(t)
				run, err := f.local.BindQABaseline(claim, spec)
				require(t, err)
				_, _, err = f.local.FindNativeTarget(owner, running.ID, baseline.ID)
				assertError(t, err, ErrNativeBusy)
				_, err = f.local.PauseProjectExecution(owner, 1, "operator")
				require(t, err)
				_, launch, err := f.local.RecordLaunchIntent(owner, run.ID, run.Revision, nil)
				assertError(t, err, ErrConflict)
				assertEqual(t, launch, false)
				require(t, f.local.FinishQABaseline(owner, run.ID, QABaselineResult{Outcome: QABaselineDeferred}))
				current, err := f.local.GetTask(owner, running.ID)
				require(t, err)
				assertEqual(t, current, running)
				_, err = f.local.EnableProjectExecution(owner, 2, "operator")
				require(t, err)
			case "capacity":
				busy := createTask(t, f.local, owner)
				f.ledger = f.local.Reservations(reservationSettings(t, `{"version":1,"global_concurrency":1}`))
				claim := takeReservation(t, f.ledger, busy)
				_, ok, err := f.ledger.SelectQA(owner, nil, nil)
				assertError(t, err, ErrReservationCapacity)
				assertEqual(t, ok, false)
				_, err = f.ledger.Release(owner, claim.ID, claim.Revision, "operator")
				require(t, err)
			case "dependency":
				prerequisite := createTask(t, f.local, owner)
				require(t, f.local.AddDependency(owner, running.ID, prerequisite.ID))
				_, ok, err := f.ledger.SelectQA(owner, nil, nil)
				require(t, err)
				assertEqual(t, ok, false)
				require(t, f.local.RemoveDependency(owner, running.ID, prerequisite.ID))
			case "ready peer":
				running, err = f.local.UpdateTask(owner, running.ID, running.Revision, TaskDraft{Title: running.Title, Priority: P2})
				require(t, err)
				peer, err := f.local.CreateExternalReview(owner, NewTask{Title: "Ready lower priority PR", Priority: P4},
					PRRevision{Identity: "fixture/qa#2", Revision: running.PR.Revision})
				require(t, err)
				// The preferred running task is acknowledged as unavailable,
				// so the same admission pass can reach the ready queued peer.
				var candidates []TaskID
				claim, ok, err := f.ledger.SelectQA(owner, nil, func(task Task) error {
					candidates = append(candidates, task.ID)
					if task.ID == running.ID {
						return ErrQATaskPrerequisite
					}
					return nil
				})
				require(t, err)
				if !ok || claim.TaskID != peer.ID || claim.QACorrectness || len(candidates) != 2 || candidates[0] != running.ID {
					t.Fatalf("stage prerequisite starved ready peer: %+v, order %v", claim, candidates)
				}
			}
			f.reserveCorrectness(t)
		})
	}
}

func TestQACorrectnessPinAndLaunchFaults(t *testing.T) {
	for _, scenario := range []string{"wrong baseline", "wrong report", "changed base", "missing baseline metadata", "corrupt latest review", "wrong latest review", "missing baseline run",
		"invalid baseline ref", "stale baseline before bind", "stale baseline at launch", "stale baseline at finish", "damaged eligibility at finish",
		"wrong launch route", "row links another attempt", "row alters decision version", "artifact provenance", "valid same-stage replay"} {
		t.Run(scenario, func(t *testing.T) {
			f := newQALedger(t)
			spec, baseline := f.completeBaseline(t)
			owner := f.task.ProjectID
			claim := f.reserveCorrectness(t)
			switch scenario {
			case "wrong baseline":
				spec.BaselineRun = RunID("run_" + strings.Repeat("a", 32))
			case "wrong report":
				spec.BaselineReport.ID = ArtifactID(strings.Repeat("b", 32))
			case "changed base":
				spec.Subject.Base.SHA = strings.Repeat("b", 40)
			case "missing baseline metadata":
				replaceEligibilityRow(t, f.db, artifactVersionNamespace(owner, f.task.ID, spec.BaselineReport.ID), versionKey(1), nil)
			case "invalid baseline ref":
				spec.BaselineReport.Version = 2
			case "stale baseline before bind":
				replaceEligibilityRow(t, f.db, qaBaselineIndex, buildIndexKey(owner, f.task.ID), []byte("bad"))
			case "missing baseline run":
				replaceEligibilityRow(t, f.db, runNamespace(owner), string(baseline.ID), nil)
			case "corrupt latest review":
				replaceEligibilityRow(t, f.db, qaCorrectnessIndex, buildIndexKey(owner, f.task.ID), []byte("bad"))
			}
			run, err := f.local.BindQABaseline(claim, spec)
			switch scenario {
			case "wrong baseline", "wrong report", "changed base", "invalid baseline ref":
				assertError(t, err, ErrConflict)
				return
			case "missing baseline metadata", "corrupt latest review", "missing baseline run", "stale baseline before bind":
				assertError(t, err, store.ErrCorrupt)
				return
			}
			require(t, err)
			if scenario == "row links another attempt" || scenario == "row alters decision version" {
				row, err := readQAStage(f.db, owner, run.ID, true)
				require(t, err)
				if scenario == "row links another attempt" {
					row.BaselineRun = RunID("run_" + strings.Repeat("a", 32))
				} else {
					row.DecisionVersion++
				}
				body, err := json.Marshal(row)
				require(t, err)
				replaceEligibilityRow(t, f.db, qaCorrectnessNamespace, string(run.ID), body)
				_, err = f.local.GetRun(owner, run.ID)
				assertError(t, err, store.ErrCorrupt)
				return
			}
			specification := resourceFixtureSpec()
			specification.CommonDir, specification.Commit, specification.Shared = spec.Repository.CommonDir, spec.Subject.Head.SHA, nil
			bundle, err := f.local.BeginRunResources(owner, run.ID, specification)
			require(t, err)
			bundle, err = f.local.AdvanceRunResources(owner, run.ID, bundle.Revision, ResourcesReady, resourceFixtureProof())
			require(t, err)
			route := "codex"
			switch scenario {
			case "wrong latest review":
				replaceEligibilityRow(t, f.db, qaCorrectnessIndex, buildIndexKey(owner, f.task.ID), []byte(baseline.ID))
			case "wrong launch route":
				route = "claude"
			case "stale baseline at launch":
				replaceEligibilityRow(t, f.db, qaBaselineIndex, buildIndexKey(owner, f.task.ID), nil)
			}
			intended, grant, err := f.local.RecordHarnessLaunch(owner, run.ID, run.Revision, bundle.Revision, route, nil)
			if scenario == "wrong latest review" || scenario == "wrong launch route" || scenario == "stale baseline at launch" {
				assertError(t, err, ErrConflict)
				return
			}
			require(t, err)
			_, _, err = f.local.RecordHarnessLaunch(owner, run.ID, run.Revision, bundle.Revision, route, nil)
			assertError(t, err, ErrConflict)
			if scenario == "valid same-stage replay" {
				replayed, err := f.local.BindQABaseline(claim, spec)
				require(t, err)
				assertEqual(t, replayed, intended)
			}
			code := 0
			_, err = f.local.FinishHarnessExecution(grant, HarnessCompletion{Outcome: HarnessSucceeded, ExitCode: &code,
				Observations: []harness.EventKind{harness.EventResult}, Stdout: HarnessOutput{Unavailable: true}, Stderr: HarnessOutput{Unavailable: true},
				Result: &harness.Result{Status: harness.ResultSuccess, Continuation: harness.Continuation{SessionID: "f199a213-81c0-7800-8aa1-bbab2a035a53"}}})
			require(t, err)
			var artifact ArtifactVersion
			if scenario == "artifact provenance" {
				artifact, err = f.artifacts.WriteBuildEvidence(intended, []byte("Build evidence cannot stand in for independent review"))
			} else {
				artifact, err = f.artifacts.WriteQABaselineEvidence(intended, []byte("independent review evidence"))
			}
			require(t, err)
			result := QABaselineResult{Outcome: QACorrectnessPass, Report: InboxArtifactRef{ID: artifact.ID, Version: 1}}
			switch scenario {
			case "stale baseline at finish":
				replaceEligibilityRow(t, f.db, qaBaselineIndex, buildIndexKey(owner, f.task.ID), nil)
			case "damaged eligibility at finish":
				replaceEligibilityRow(t, f.db, splitNamespace(owner), string(f.task.ID), []byte("{}"))
			}
			err = f.local.FinishQABaseline(owner, run.ID, result)
			if scenario == "artifact provenance" || scenario == "stale baseline at finish" {
				assertError(t, err, ErrConflict)
				return
			}
			if scenario == "damaged eligibility at finish" {
				assertError(t, err, store.ErrCorrupt)
				return
			}
			require(t, err)
			require(t, f.local.CheckRunResourceRemoval(owner, run.ID))
			_, ok, err := f.ledger.SelectQA(owner, nil, nil)
			require(t, err)
			assertEqual(t, ok, false)
		})
	}
}

func TestQACorrectnessPendingStageFencesNewHead(t *testing.T) {
	f := newQALedger(t)
	owner := f.task.ProjectID
	spec, _ := f.completeBaseline(t)
	claim := f.reserveCorrectness(t)
	run, err := f.local.BindQABaseline(claim, spec)
	require(t, err)
	current, err := f.local.GetTask(owner, f.task.ID)
	require(t, err)
	newPR := current.PR
	newPR.Revision = strings.Repeat("b", 40)
	next, err := f.local.UpdatePRRevision(owner, current.ID, current.Revision, newPR)
	require(t, err)
	_, err = f.ledger.Release(owner, claim.ID, claim.Revision, "fixture")
	require(t, err)
	_, ok, err := f.ledger.SelectQA(owner, nil, nil)
	require(t, err)
	assertEqual(t, ok, false)
	require(t, f.local.FinishQABaseline(owner, run.ID, QABaselineResult{Outcome: QABaselineIncomplete, Message: "Fixture stage interrupted"}))
	materialized, err := f.local.GetTask(owner, current.ID)
	require(t, err)
	assertEqual(t, materialized, next)
	claim, ok, err = f.ledger.SelectQA(owner, nil, nil)
	require(t, err)
	if !ok || claim.QACorrectness || claim.TaskRevision != next.Revision {
		t.Fatalf("new head did not return to baseline after stage reconciliation: %+v", claim)
	}
}

func TestQAStageAdmissionRejectsUnavailableOrDamagedSiblingStage(t *testing.T) {
	for _, scenario := range []string{"generic QA running", "pending baseline with released claim", "damaged correctness on queued task", "damaged correctness on running task", "pending correctness with released claim"} {
		t.Run(scenario, func(t *testing.T) {
			f := newQALedger(t)
			owner := f.task.ProjectID
			indexKey := buildIndexKey(owner, f.task.ID)
			switch scenario {
			case "generic QA running":
				_, err := f.local.TransitionTask(owner, f.task.ID, f.task.Revision, StartQA, f.task.PR)
				require(t, err)
			case "pending baseline with released claim":
				claim, _ := f.bind(t)
				_, err := f.ledger.Release(owner, claim.ID, claim.Revision, "fixture")
				require(t, err)
			case "damaged correctness on queued task":
				replaceEligibilityRow(t, f.db, qaCorrectnessIndex, indexKey, []byte("bad"))
			case "damaged correctness on running task":
				f.completeBaseline(t)
				replaceEligibilityRow(t, f.db, qaCorrectnessIndex, indexKey, []byte("bad"))
			case "pending correctness with released claim":
				spec, _ := f.completeBaseline(t)
				claim := f.reserveCorrectness(t)
				_, err := f.local.BindQABaseline(claim, spec)
				require(t, err)
				_, err = f.ledger.Release(owner, claim.ID, claim.Revision, "fixture")
				require(t, err)
				task, err := f.local.GetTask(owner, f.task.ID)
				require(t, err)
				changed := task.PR
				changed.Revision = strings.Repeat("b", 40)
				task, err = f.local.UpdatePRRevision(owner, task.ID, task.Revision, changed)
				require(t, err)
				f.spec.Subject.Head.SHA = changed.Revision
				claim = takeReservation(t, f.ledger, task)
				_, err = f.local.BindQABaseline(claim, f.spec)
				assertError(t, err, ErrConflict)
				_, err = f.ledger.Release(owner, claim.ID, claim.Revision, "fixture")
				require(t, err)
			}
			_, ok, err := f.ledger.SelectQA(owner, nil, nil)
			assertEqual(t, ok, false)
			if strings.HasPrefix(scenario, "damaged") {
				assertError(t, err, store.ErrCorrupt)
			} else {
				require(t, err)
			}
		})
	}
}

func TestQACorrectnessRejectsCrossStageRowsAndWalksIndex(t *testing.T) {
	f := newQALedger(t)
	owner := f.task.ProjectID
	spec, baseline := f.completeBaseline(t)
	firstClaim := f.reserveCorrectness(t)
	first, err := f.local.BindQABaseline(firstClaim, spec)
	require(t, err)
	require(t, f.local.FinishQABaseline(owner, first.ID, QABaselineResult{Outcome: QABaselineDeferred}))
	secondClaim := f.reserveCorrectness(t)
	second, err := f.local.BindQABaseline(secondClaim, spec)
	require(t, err)

	page, err := f.local.ListQACorrectness(PageRequest{Limit: 1})
	require(t, err)
	continued, err := f.local.ListQACorrectness(PageRequest{Cursor: page.NextCursor, Limit: 1})
	require(t, err)
	if len(page.Items) != 1 || len(continued.Items) != 1 || page.Items[0].RunID == continued.Items[0].RunID {
		t.Fatalf("pagination lost independent attempts: %+v, %+v", page, continued)
	}
	row, err := readQAStage(f.db, owner, second.ID, true)
	require(t, err)
	row.Outcome = QABaselineSucceeded
	_, _, err = writeQABaseline(row)
	assertError(t, err, ErrInvalid)

	older, err := readQABaseline(f.db, owner, baseline.ID)
	require(t, err)
	older.BaselineReport = spec.BaselineReport
	_, _, err = writeQABaseline(older)
	assertError(t, err, ErrInvalid)
}
