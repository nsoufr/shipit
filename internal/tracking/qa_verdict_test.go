package tracking

import (
	json "encoding/json/v2"
	"strings"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/scm"
	"github.com/contribyard/shipit/internal/scm/publication"
	"github.com/contribyard/shipit/internal/store"
)

func (f qaLedger) verdictFixture(t *testing.T) (Task, QAVerdict) {
	t.Helper()
	spec, _ := f.specializedFixture(t)
	f.finishSpecializedFixture(t, spec, f.reserveSpecialized(t, QAApplicability), 0)
	task, err := f.local.GetTask(f.task.ProjectID, f.task.ID)
	require(t, err)
	attempt, err := f.local.QAAttemptForVerdict(task)
	require(t, err)
	assertEqual(t, attempt.Complete(), true)
	subject := attempt.Baseline.Subject
	return task, QAVerdict{Attempt: attempt, Outcome: QAVerdictPass, Observed: &subject, Body: "Pinned fixture evidence",
		Scope: scm.PublicationScope{Provider: "github", Endpoint: "https://fixture.example", AuthorID: 21}, TokenEnv: "SHIPIT_TEST_QA_TOKEN"}
}

func TestQAVerdictStoreFencesAndRetainsReceipts(t *testing.T) {
	for _, scenario := range []string{"mixed results", "changed subject", "changed revision", "closed DB", "wrong verdict", "corrupt delivery",
		"corrupt verdict", "prior race", "missing task", "paused", "unknown native", "revoked", "bad receipt", "write once"} {
		t.Run(scenario, func(t *testing.T) {
			f := newQALedger(t)
			task, verdict := f.verdictFixture(t)
			switch scenario {
			case "mixed results":
				verdict.Attempt.Correctness.Report.ID = ArtifactID(strings.Repeat("e", 32))
				assertError(t, f.local.RecordQAVerdict(task, verdict), ErrConflict)
				return
			case "changed subject":
				other := *verdict.Observed
				other.Base.SHA = strings.Repeat("f", 40)
				verdict.Observed = &other
				assertError(t, f.local.RecordQAVerdict(task, verdict), ErrInvalid)
				return
			case "changed revision":
				_, err := f.local.UpdateTask(task.ProjectID, task.ID, task.Revision, TaskDraft{Title: "Benign edit", Priority: P3})
				require(t, err)
				assertError(t, f.local.RecordQAVerdict(task, verdict), ErrConflict)
				return
			case "closed DB":
				require(t, f.db.Close())
				_, err := f.local.QAAttemptForVerdict(task)
				assertError(t, err, store.ErrClosed)
				return
			}
			require(t, f.local.RecordQAVerdict(task, verdict))
			current, err := f.local.GetTask(task.ProjectID, task.ID)
			require(t, err)
			assertEqual(t, current.Phase, PhaseShip)
			empty, err := f.local.QAAttemptForVerdict(current)
			require(t, err)
			assertEqual(t, empty, QAAttempt{})
			intent := verdict.Publication(scm.PublishReport)
			commit := func(v QAVerdict, p scm.Publication, prior QADelivery) error {
				return f.local.CommitQADispatch(v, p, prior, nil, nil, nil)
			}
			switch scenario {
			case "wrong verdict":
				wrong := verdict
				wrong.Body = "Unpinned comment body"
				assertError(t, commit(wrong, wrong.Publication(scm.PublishReport), QADelivery{}), ErrConflict)
				assertError(t, commit(verdict, verdict.Publication(scm.PublishDraft), QADelivery{}), ErrInvalid)
			case "corrupt delivery":
				require(t, f.db.Write([]store.Change{{Namespace: qaDeliveryNamespace, Key: intent.ID, Value: []byte("{}")}}, []store.NewEvent{{Namespace: "fixture"}}))
				_, err := f.local.GetQADelivery(intent.ID)
				assertError(t, err, store.ErrCorrupt)
				assertError(t, commit(verdict, intent, QADelivery{}), store.ErrCorrupt)
			case "corrupt verdict":
				key := string(verdict.Attempt.Baseline.RunID)
				require(t, f.db.Write([]store.Change{{Namespace: qaVerdictNamespace, Key: key, Value: []byte("{}")}}, []store.NewEvent{{Namespace: "fixture"}}))
				assertError(t, commit(verdict, intent, QADelivery{}), store.ErrCorrupt)
				_, err := f.local.ListQAVerdicts(PageRequest{})
				assertError(t, err, store.ErrCorrupt)
			case "prior race":
				prior := QADelivery{Reason: "Credential unavailable", RetryAt: fixtureTime.Add(time.Minute)}
				require(t, f.local.RecordQADelivery(verdict, intent, QADelivery{}, prior))
				assertError(t, commit(verdict, intent, QADelivery{}), ErrConflict)
				require(t, commit(verdict, intent, prior))
			case "missing task":
				require(t, f.db.Write([]store.Change{{Namespace: taskNamespace(task.ProjectID), Key: string(task.ID), Delete: true}}, []store.NewEvent{{Namespace: "fixture"}}))
				assertError(t, commit(verdict, intent, QADelivery{}), ErrNotFound)
				assertError(t, f.local.CheckQAIntakeDelivery(verdict), ErrNotFound)
			case "paused":
				_, err := f.local.PauseProjectExecution(task.ProjectID, 1, "Human")
				require(t, err)
				assertError(t, commit(verdict, intent, QADelivery{}), ErrQADeliveryPaused)
			case "unknown native":
				require(t, f.db.Write([]store.Change{{Namespace: nativeAudit, Key: reservationActiveKey(task.ProjectID, task.ID), Value: []byte("{}")}}, []store.NewEvent{{Namespace: "fixture"}}))
				assertError(t, commit(verdict, intent, QADelivery{}), store.ErrCorrupt)
			case "revoked":
				decide(t, f.local, current, Stop, PlanVersion{})
				assertError(t, commit(verdict, intent, QADelivery{}), ErrQADeliveryRevoked)
			case "bad receipt":
				bad := QADelivery{Dispatched: true, Result: publication.Result{ID: intent.ID, Status: publication.Confirmed}}
				assertError(t, f.local.RecordQADelivery(verdict, intent, QADelivery{}, bad), ErrInvalid)
				bad.Result.Status = publication.Prepared
				assertEqual(t, bad.valid(intent.ID), false)
			case "write once":
				require(t, commit(verdict, intent, QADelivery{}))
				prior, err := f.local.GetQADelivery(intent.ID)
				require(t, err)
				assertEqual(t, prior.Dispatched, true)
				assertError(t, commit(verdict, intent, QADelivery{}), ErrConflict)
				decide(t, f.local, current, Stop, PlanVersion{})
				next := QADelivery{Dispatched: true, Result: publication.Result{ID: intent.ID, Status: publication.Confirmed,
					Receipt: scm.PublicationReceipt{ObjectID: 11, Pull: intent.Pull, PullID: intent.PullID, Head: intent.Head,
						AuthorID: verdict.Scope.AuthorID, Evidence: scm.CreatedPublication}}}
				require(t, f.local.RecordQADelivery(verdict, intent, prior, next))
				assertError(t, f.local.RecordQADelivery(verdict, intent, next, prior), ErrInvalid)
			}
		})
	}
}

func TestQABaseRecoveryHoldsAndCorruption(t *testing.T) {
	for _, scenario := range []string{"stale task", "unchanged base", "wrong report", "active claim", "pending run", "held native", "corrupt correctness index",
		"corrupt specialized index", "corrupt baseline index", "corrupt recovery history"} {
		t.Run(scenario, func(t *testing.T) {
			f := newQALedger(t)
			spec, baseline := f.completeBaseline(t)
			owner := f.task.ProjectID
			task, err := f.local.GetTask(owner, f.task.ID)
			require(t, err)
			proof := QABaseRecovery{Baseline: QAStageRef{Run: baseline.ID, Report: spec.BaselineReport},
				Previous: spec.Subject, Current: spec.Subject}
			proof.Current.Base.SHA = strings.Repeat("b", 40)
			input := DecisionInput{Action: RetryQA, Actor: "Operator", PR: task.PR}
			want := ErrConflict
			switch scenario {
			case "stale task":
				task.Revision--
			case "unchanged base":
				proof.Current.Base = proof.Previous.Base
				want = ErrInvalid
			case "wrong report":
				proof.Baseline.Report.ID = ArtifactID(strings.Repeat("e", 32))
			case "active claim":
				f.reserveCorrectness(t)
			case "pending run":
				_, err := f.local.BindQABaseline(f.reserveCorrectness(t), spec)
				require(t, err)
			case "held native":
				target, _, err := f.local.FindNativeTarget(owner, task.ID, baseline.ID)
				require(t, err)
				_, err = f.local.RecordNativeLaunch(target, baseline.ID)
				require(t, err)
			case "corrupt correctness index", "corrupt specialized index", "corrupt baseline index":
				namespace := map[string]string{"corrupt correctness index": qaCorrectnessIndex,
					"corrupt specialized index": QAApplicability.namespace() + ".latest", "corrupt baseline index": qaBaselineIndex}[scenario]
				require(t, f.db.Write([]store.Change{{Namespace: namespace, Key: buildIndexKey(owner, task.ID), Value: []byte("broken-run")}}, []store.NewEvent{{Namespace: "fixture"}}))
				want = store.ErrCorrupt
			case "corrupt recovery history":
				_, decision, err := f.local.RetryInvalidatedQA(owner, task.ID, task.Revision, input, proof)
				require(t, err)
				bogus := decision
				bogus.ReviewedRevision = 2
				assertEqual(t, bogus.Valid(), false)
				decision.QABaseRecovery.Baseline.Report.ID = ArtifactID(strings.Repeat("e", 32))
				raw, err := json.Marshal(decision)
				require(t, err)
				require(t, f.db.Write([]store.Change{{Namespace: decisionNamespace(owner, task.ID), Key: versionKey(decision.Version), Value: raw}}, []store.NewEvent{{Namespace: "fixture"}}))
				_, err = f.local.GetTaskDecision(owner, task.ID, decision.Version)
				assertError(t, err, store.ErrCorrupt)
				return
			}
			_, _, err = f.local.RetryInvalidatedQA(owner, task.ID, task.Revision, input, proof)
			assertError(t, err, want)
		})
	}
}

func TestQAActionsRequireTheReleasedOwnedImplementation(t *testing.T) {
	for _, choice := range []string{"repair owned", "return to shaping", "same commits in contributor fork", "damaged ownership record", "damaged QA ownership", "obsolete plan", "damaged decision"} {
		t.Run(choice, func(t *testing.T) {
			f := newBuildLedgerFixture(t)
			owner, priorRun := f.task.ProjectID, f.run.ID
			candidate := f.stop(t)
			require(t, f.local.FenceBuildPush(owner, priorRun, candidate))
			require(t, f.local.FenceBuildDraft(owner, priorRun))
			build, err := f.local.GetBuild(owner, priorRun)
			require(t, err)
			repo := f.spec.SCM.Repository
			pull := scm.PullRequest{Repository: repo, Number: 7}
			head := scm.PublicationRevision{Repository: repo, Branch: build.Branch, SHA: candidate.Head}
			base := scm.PublicationRevision{Repository: repo, Branch: f.spec.SCM.BaseBranch, SHA: f.spec.BaseSHA}
			require(t, f.local.FinishBuild(owner, priorRun, BuildResult{Outcome: BuildReady, BranchObserved: true, BranchHead: candidate.Head,
				Pull: BuildPull{Number: pull.Number, ID: 12, Branch: head.Branch, Head: head.SHA},
				Publication: publication.Result{ID: string(priorRun), Status: publication.Confirmed, Receipt: scm.PublicationReceipt{
					Pull: pull, PullID: 12, ObjectID: 12, AuthorID: f.spec.SCM.AuthorID, Head: head, Base: base, Evidence: scm.CreatedPublication}}}))
			task, err := f.local.GetTask(owner, f.task.ID)
			require(t, err)
			assertEqual(t, task.Phase, PhaseQA)
			if choice == "same commits in contributor fork" {
				head.Repository = scm.Repository{Owner: "contributor", Name: repo.Name, ID: 91}
			}
			ledger := f.local.Reservations(reservationSettings(t, ""))
			claim, selected, err := ledger.SelectQABaseline(owner, nil, nil)
			require(t, err)
			assertEqual(t, selected, true)
			run, err := f.local.BindQABaseline(claim, QABaselineSpec{Route: f.spec.Route, Repository: f.spec.Repository,
				Subject: QAPullSubject{Pull: pull, ID: 12, Head: head, Base: base}, Plan: task.Plan, DecisionVersion: task.DecisionVersion})
			require(t, err)
			require(t, f.local.FinishQABaseline(owner, run.ID, QABaselineResult{Outcome: QABaselineIncomplete, Message: "Tests unavailable."}))
			failed, err := f.local.GetTask(owner, task.ID)
			require(t, err)
			if choice == "obsolete plan" || choice == "damaged decision" {
				attempt, err := f.local.QAAttemptForVerdict(failed)
				require(t, err)
				result := QAVerdict{Attempt: attempt, Outcome: QAVerdictIncomplete, Body: "The baseline was incomplete."}
				want := ErrConflict
				if choice == "obsolete plan" {
					_, err := f.artifacts.AppendArtifact(owner, task.ID, failed.Plan.ArtifactID, ArtifactDraft{
						Title: "Updated scope", Provenance: Provenance{Source: SourceUnknown, Author: "Operator"},
					}, strings.NewReader("Updated requirements"))
					require(t, err)
				} else {
					require(t, f.db.Write([]store.Change{{Namespace: decisionNamespace(owner, task.ID),
						Key: versionKey(failed.DecisionVersion), Value: []byte("{}")}}, []store.NewEvent{{Namespace: "fixture"}}))
					want = store.ErrCorrupt
				}
				assertError(t, f.local.RecordQAVerdict(failed, result), want)
				return
			}
			if choice == "damaged QA ownership" {
				require(t, f.db.Write([]store.Change{{Namespace: qaBaselineIndex, Key: buildIndexKey(owner, task.ID), Value: []byte("missing")}},
					[]store.NewEvent{{Namespace: "fixture"}}))
			}
			if choice == "damaged ownership record" {
				require(t, f.db.Write([]store.Change{{Namespace: buildLatestNamespace, Key: buildIndexKey(owner, task.ID), Value: []byte("missing")}},
					[]store.NewEvent{{Namespace: "fixture"}}))
			}
			action := Repair
			if choice == "return to shaping" {
				action = ReturnToShaping
			}
			next, decision, err := f.local.RecordHumanDecision(owner, task.ID, failed.Revision,
				DecisionInput{Action: action, Actor: "Operator", PR: failed.PR, Plan: failed.Plan})
			switch choice {
			case "same commits in contributor fork":
				assertError(t, err, ErrTransition)
			case "damaged ownership record", "damaged QA ownership":
				assertError(t, err, store.ErrCorrupt)
			case "return to shaping":
				require(t, err)
				assertEqual(t, next.Phase, PhaseShaping)
				assertEqual(t, decision.Plan, failed.Plan)
			default:
				require(t, err)
				assertEqual(t, next.Phase, PhaseBuild)
				assertEqual(t, next.Plan, failed.Plan)
				assertEqual(t, decision.Handoff.SourceCommit, f.spec.Source)
			}
		})
	}
}

func TestQAVerdictRejectsInterruptedAndDamagedStageChains(t *testing.T) {
	for _, scenario := range []string{"live stage", "wrong baseline run", "missing correctness index", "missing current correctness pointer", "stale report bind", "mixed subjects", "mixed dependency"} {
		t.Run(scenario, func(t *testing.T) {
			f := newQALedger(t)
			if scenario == "live stage" {
				spec, _ := f.completeBaseline(t)
				claim := f.reserveCorrectness(t)
				_, err := f.local.BindQABaseline(claim, spec)
				require(t, err)
				task, err := f.local.GetTask(f.task.ProjectID, f.task.ID)
				require(t, err)
				got, err := f.local.QAAttemptForVerdict(task)
				require(t, err)
				assertEqual(t, got, QAAttempt{})
				return
			}
			task, verdict := f.verdictFixture(t)
			if scenario == "missing current correctness pointer" {
				require(t, f.db.Write([]store.Change{{Namespace: qaCorrectnessIndex,
					Key: buildIndexKey(task.ProjectID, task.ID), Delete: true}}, []store.NewEvent{{Namespace: "fixture"}}))
				_, err := f.local.QAAttemptForVerdict(task)
				assertError(t, err, ErrConflict)
				return
			}
			stage := verdict.Attempt.Correctness
			namespace, key := stage.namespace(), string(stage.RunID)
			switch scenario {
			case "wrong baseline run":
				stage = verdict.Attempt.Baseline
				namespace, key = runNamespace(task.ProjectID), string(stage.RunID)
			case "missing correctness index":
				namespace, key = qaCorrectnessIndex, buildIndexKey(task.ProjectID, task.ID)
			case "stale report bind":
				stage.Report.ID = ArtifactID(strings.Repeat("a", 32))
			case "mixed subjects":
				stage.Subject.Base.SHA = strings.Repeat("c", 40)
			case "mixed dependency":
				stage = verdict.Attempt.Specialized[0]
				namespace, key = stage.namespace(), string(stage.RunID)
				stage.Specialized.Correctness.Report.ID = ArtifactID(strings.Repeat("a", 32))
			}
			data, err := json.Marshal(stage)
			require(t, err)
			require(t, f.db.Write([]store.Change{{Namespace: namespace, Key: key, Value: data}}, []store.NewEvent{{Namespace: "fixture"}}))
			result, err := f.local.QAAttemptForVerdict(task)
			if err == nil || result.Baseline.RunID != "" {
				t.Fatalf("damaged stage chain produced a verdict candidate: %+v, %v", result, err)
			}
		})
	}
}

func TestQAVerdictRejectsInvalidMetadataAndClock(t *testing.T) {
	for _, scenario := range []string{"wrong outcome", "empty body", "invalid UTF8", "inbox clock", "max task revision", "damaged execution control", "stale verdict dispatch"} {
		t.Run(scenario, func(t *testing.T) {
			f := newQALedger(t)
			task, verdict := f.verdictFixture(t)
			switch scenario {
			case "empty body":
				verdict.Body = ""
				assertError(t, f.local.RecordQAVerdict(task, verdict), ErrInvalid)
			case "wrong outcome":
				verdict.Outcome = "UNKNOWN"
				assertError(t, f.local.RecordQAVerdict(task, verdict), ErrInvalid)
			case "invalid UTF8":
				verdict.Body = string([]byte{255})
				if err := f.local.RecordQAVerdict(task, verdict); err == nil {
					t.Fatal("invalid UTF-8 verdict was committed")
				}
			case "inbox clock":
				verdict.Outcome = QAVerdictIncomplete
				f.local = NewLocal(f.db, func() time.Time { return time.Time{} })
				assertError(t, f.local.RecordQAVerdict(task, verdict), ErrInvalid)
			case "max task revision":
				task.Revision = ^uint64(0)
				data, err := json.Marshal(task)
				require(t, err)
				require(t, f.db.Write([]store.Change{{Namespace: taskNamespace(task.ProjectID), Key: string(task.ID), Value: data}},
					[]store.NewEvent{{Namespace: "fixture"}}))
				assertError(t, f.local.RecordQAVerdict(task, verdict), ErrConflict)
			default:
				require(t, f.local.RecordQAVerdict(task, verdict))
				intent := verdict.Publication(scm.PublishReport)
				if scenario == "damaged execution control" {
					require(t, f.db.Write([]store.Change{{Namespace: executionNamespace, Key: string(task.ProjectID), Value: []byte("{}")}},
						[]store.NewEvent{{Namespace: "fixture"}}))
				} else {
					require(t, f.db.Write([]store.Change{{Namespace: qaBaselineIndex, Key: buildIndexKey(task.ProjectID, task.ID), Value: []byte("missing")}},
						[]store.NewEvent{{Namespace: "fixture"}}))
				}
				assertError(t, f.local.CommitQADispatch(verdict, intent, QADelivery{}, nil, nil, nil), store.ErrCorrupt)
			}
		})
	}
}

func TestQAVerdictUsesValidRunRoleAndVersion(t *testing.T) {
	f := newQALedger(t)
	task, verdict := f.verdictFixture(t)
	row := verdict.Attempt.Baseline
	row.RunID = verdict.Attempt.Correctness.RunID
	assertError(t, checkTerminalQAStage(f.db, row), store.ErrCorrupt)
	row = verdict.Attempt.Baseline
	row.Report.Version++
	assertError(t, checkTerminalQAStage(f.db, row), store.ErrCorrupt)
	row.RunID = RunID("run_" + strings.Repeat("e", 32))
	assertError(t, checkTerminalQAStage(f.db, row), ErrNotFound)
	assertError(t, f.local.RecordQAVerdict(task, QAVerdict{}), ErrInvalid)
	proof := QABaseRecovery{Baseline: verdict.Attempt.Baseline.stageRef(), Previous: row.Subject, Current: row.Subject}
	proof.Current.Base.SHA = strings.Repeat("c", 40)
	_, err := f.local.qaRecoveryConditions(f.task, proof)
	assertError(t, err, ErrTransition)
	require(t, f.local.RecordQAVerdict(task, verdict))
	page, err := f.local.ListQAVerdicts(PageRequest{Cursor: qaVerdictNamespace + ":" + string(verdict.Attempt.Baseline.RunID)})
	require(t, err)
	assertEqual(t, len(page.Items), 0)
}

func TestQADeliveryRejectsCorruptOrUnpersistableReceipts(t *testing.T) {
	f := newQALedger(t)
	task, verdict := f.verdictFixture(t)
	require(t, f.local.RecordQAVerdict(task, verdict))
	intent := verdict.Publication(scm.PublishReport)
	require(t, f.local.CommitQADispatch(verdict, intent, QADelivery{}, nil, nil, nil))
	prior, err := f.local.GetQADelivery(intent.ID)
	require(t, err)
	next := QADelivery{Dispatched: true, Result: publication.Result{ID: intent.ID, Status: publication.Confirmed,
		Receipt: scm.PublicationReceipt{ObjectID: 11, Pull: intent.Pull, PullID: intent.PullID, Head: intent.Head,
			AuthorID: verdict.Scope.AuthorID, Evidence: scm.CreatedPublication}}}
	invalid := next
	invalid.Result.ID = "another-operation"
	assertError(t, f.local.RecordQADelivery(verdict, intent, prior, invalid), ErrInvalid)
	raced := prior
	raced.Reason = "Different recorded dispatch result"
	assertError(t, f.local.RecordQADelivery(verdict, intent, raced, next), ErrConflict)
	clock := NewLocal(f.db, func() time.Time { return time.Time{} })
	assertError(t, clock.RecordQADelivery(verdict, intent, prior, next), ErrInvalid)
	clock = NewLocal(f.db, func() time.Time { return time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC) })
	assertError(t, clock.RecordQADelivery(verdict, intent, prior, next), ErrInvalid)
	got, err := f.local.GetQADelivery(intent.ID)
	require(t, err)
	assertEqual(t, got, prior)
}
