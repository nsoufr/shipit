package tracking

import (
	"context"
	"encoding/json"
	"math"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/scm"
	"github.com/contribyard/shipit/internal/scm/publication"
	"github.com/contribyard/shipit/internal/store"
)

func pendingPull(subject QAPullSubject) PRObservation {
	return PRObservation{Pull: subject.Pull, PullID: subject.ID, State: PRPending, Head: subject.Head.SHA, Base: subject.Base.SHA}
}

func TestPRObservationFreshHeadSourceAndDecisionFences(t *testing.T) {
	local, _ := backendFixture(t)
	owner := projectID(1)
	createProject(t, local, owner)
	a := PRSource{Subject: intakeSubject(7), Context: scm.PullContext{Title: "Original title", Body: "Original requirements."}}
	first, err := local.IntakeExternalReview(t.Context(), owner, a)
	require(t, err)
	task := first.Task
	task = advance(t, local, task, StartQA, task.PR)
	task = advance(t, local, task, ReportQAIncomplete, task.PR)
	a.Context.Body = "Explicitly selected requirements for A."
	selectedA, err := local.IntakeExternalReview(t.Context(), owner, a)
	require(t, err)
	task, oldDecision, err := local.RecordHumanDecision(owner, task.ID, task.Revision,
		DecisionInput{Action: RetryQA, Actor: "Operator", PR: task.PR, PRSource: selectedA.Current.ID})
	require(t, err)
	task = advance(t, local, task, StartQA, task.PR)
	task = advance(t, local, task, ReportQAPass, task.PR)
	initial := pendingPull(a.Subject)
	initial.ProviderUpdatedAt = fixtureTime
	require(t, local.RecordPRObservation(t.Context(), task, PRObservation{}, initial, &a))
	prior, err := local.GetPRObservation(owner, task.ID)
	require(t, err)

	b := a
	b.Subject.Head.SHA = strings.Repeat("b", 40)
	b.Context.Body = "New head B requirements."
	c := b
	c.Subject.Head.SHA = strings.Repeat("c", 40)
	c.Context.Body = "New head C requirements."
	pendingC := pendingPull(c.Subject)
	pendingC.ProviderUpdatedAt = fixtureTime.Add(time.Second)
	require(t, local.RecordPRObservation(t.Context(), task, prior, pendingC, &c))
	assertError(t, local.RecordPRObservation(t.Context(), task, prior, pendingPull(b.Subject), &b), ErrConflict)
	taskC, err := local.GetTask(owner, task.ID)
	require(t, err)
	assertEqual(t, taskC.Phase, PhaseQA)
	assertEqual(t, taskC.Status, StatusQueued)
	assertEqual(t, taskC.Revision, task.Revision+1)
	assertEqual(t, taskC.PRHeadRevision, taskC.Revision)
	assertEqual(t, taskC.OriginalReport, first.Task.OriginalReport)
	assertEqual(t, taskC.DecisionVersion, oldDecision.Version)
	observedC, err := local.GetPRObservation(owner, task.ID)
	require(t, err)
	assertError(t, local.RecordPRObservation(t.Context(), taskC, observedC, pendingPull(b.Subject), &b), ErrConflict)
	source, gaps, err := local.ExternalReviewSource(taskC, c.Subject)
	require(t, err)
	if source == nil || source.ID != c.key() || len(gaps) != 0 {
		t.Fatalf("new head inherited old source decision: %+v %q", source, gaps)
	}

	edited := c
	edited.Context.Body = "Same-head edit after the automatic observation."
	require(t, local.RecordPRObservation(t.Context(), taskC, observedC, pendingC, &edited))
	source, gaps, err = local.ExternalReviewSource(taskC, c.Subject)
	require(t, err)
	if source == nil || source.ID != c.key() || len(gaps) != 1 || !strings.Contains(gaps[0], edited.key()) {
		t.Fatalf("same-head drift overwrote the pinned external source: %+v %q", source, gaps)
	}
	current, err := local.GetTask(owner, task.ID)
	require(t, err)
	assertEqual(t, current.Revision, taskC.Revision)
	assertEqual(t, current.DecisionVersion, taskC.DecisionVersion)
	current = advance(t, local, current, StartQA, current.PR)
	current = advance(t, local, current, ReportQAIncomplete, current.PR)
	retry := DecisionInput{Action: RetryQA, Actor: "Operator", PR: current.PR}
	current, nextDecision, err := local.RecordHumanDecision(owner, current.ID, current.Revision, retry)
	require(t, err)
	assertEqual(t, nextDecision.PRSource, "")
	source, gaps, err = local.ExternalReviewSource(current, c.Subject)
	require(t, err)
	if source == nil || source.ID != c.key() || len(gaps) != 1 {
		t.Fatalf("default RetryQA did not retain the pinned automatic source: %+v %q", source, gaps)
	}
	current = advance(t, local, current, StartQA, current.PR)
	current = advance(t, local, current, ReportQAIncomplete, current.PR)
	retry.PRSource = edited.key()
	current, nextDecision, err = local.RecordHumanDecision(owner, current.ID, current.Revision, retry)
	require(t, err)
	source, gaps, err = local.ExternalReviewSource(current, c.Subject)
	require(t, err)
	if source == nil || source.ID != edited.key() || len(gaps) != 0 || nextDecision.PRSource != edited.key() {
		t.Fatalf("same-head explicit source selection did not supersede the automatic pin: %+v %q", source, gaps)
	}
	oldSource, _, err := local.ExternalReviewSource(task, a.Subject)
	require(t, err)
	if oldSource == nil || oldSource.ID != oldDecision.PRSource {
		t.Fatalf("historical decision source was rewritten: %+v", oldSource)
	}
}

func TestPRObservationSeparatesLifecycleAndStop(t *testing.T) {
	f := newQALedger(t)
	task, subject := f.task, f.spec.Subject
	owner := task.ProjectID
	snapshot := func() PRObservation {
		receipt, err := f.local.GetPRObservation(owner, task.ID)
		require(t, err)
		return receipt
	}
	assertEqual(t, snapshot(), PRObservation{})
	pending := pendingPull(subject)
	require(t, f.local.RecordPRObservation(t.Context(), task, PRObservation{}, pending, nil))
	first := snapshot()
	require(t, f.local.CheckPRObservation(task, subject))
	events, err := f.db.Events(0, 100)
	require(t, err)
	require(t, f.local.RecordPRObservation(t.Context(), task, first, pending, nil))
	repeated, err := f.db.Events(0, 100)
	require(t, err)
	assertEqual(t, repeated, events)

	closed := pending
	closed.State = PRClosed
	require(t, f.local.RecordPRObservation(t.Context(), task, first, closed, nil))
	assertEqual(t, snapshot().State, PRClosed)
	assertEqual(t, snapshot().Merge, PRMergeReceipt{})
	assertError(t, f.local.CheckPRObservation(task, subject), ErrConflict)

	stopped, _ := decide(t, f.local, task, Stop, PlanVersion{})
	assertError(t, f.local.RecordPRObservation(t.Context(), task, snapshot(), pending, nil), ErrConflict)
	merged := closed
	merged.State = PRMerged
	merged.Merge.Revision = strings.Repeat("f", 40)
	merged.Merge.MergedAt = fixtureTime.Add(-time.Minute)
	require(t, f.local.RecordPRObservation(t.Context(), stopped, snapshot(), merged, nil))
	mergeReceipt := snapshot()
	if mergeReceipt.State != PRMerged || mergeReceipt.ProjectID != owner || mergeReceipt.TaskID != task.ID ||
		mergeReceipt.Merge != (PRMergeReceipt{Revision: merged.Merge.Revision, MergedAt: merged.Merge.MergedAt, ObservedAt: fixtureTime}) {
		t.Fatalf("incorrect external merge receipt: %+v", mergeReceipt)
	}
	assertError(t, f.local.RecordPRObservation(t.Context(), stopped, mergeReceipt, pending, nil), ErrConflict)
	changed := merged
	changed.Merge.Revision = strings.Repeat("e", 40)
	assertError(t, f.local.RecordPRObservation(t.Context(), stopped, mergeReceipt, changed, nil), ErrConflict)
	unknown := PRObservation{Pull: pending.Pull, State: PRUnavailable}
	require(t, f.local.RecordPRObservation(t.Context(), stopped, mergeReceipt, unknown, nil))
	got := snapshot()
	if got.State != PRUnavailable || got.Merge != mergeReceipt.Merge || got.PullID != subject.ID {
		t.Fatalf("provider outage erased an observed merge: %+v", got)
	}
	current, err := f.local.GetTask(owner, task.ID)
	require(t, err)
	assertEqual(t, current, stopped)
	verdicts, err := f.local.ListQAVerdicts(PageRequest{})
	require(t, err)
	assertEqual(t, len(verdicts.Items), 0)
}

func TestPRObservationPreservesHeldProcessAcrossRapidHeads(t *testing.T) {
	f := newQALedger(t)
	owner, subject := f.task.ProjectID, f.spec.Subject
	claim, run := f.bind(t)
	bundle := f.ready(t, run, subject.Head.SHA)
	_, _, err := f.local.RecordHarnessLaunch(owner, run.ID, run.Revision, bundle.Revision, "codex", nil)
	require(t, err)
	require(t, f.local.RecoverInterruptedExecutions(t.Context()))
	task, err := f.local.GetTask(owner, f.task.ID)
	require(t, err)
	prior := PRObservation{}
	for _, head := range []string{"b", "c", "a"} {
		nextSubject := subject
		nextSubject.Head.SHA = strings.Repeat(head, 40)
		source := PRSource{Subject: nextSubject}
		require(t, f.local.RecordPRObservation(t.Context(), task, prior, pendingPull(nextSubject), &source))
		prior, err = f.local.GetPRObservation(owner, task.ID)
		require(t, err)
		task, err = f.local.GetTask(owner, task.ID)
		require(t, err)
		assertEqual(t, task.PR, nextSubject.revision())
		assertEqual(t, task.Status, StatusQueued)
	}
	assertEqual(t, task.PR, f.task.PR)
	if task.PRHeadRevision == 0 || (QABaseline{QABaselineSpec: f.spec}).matches(task) {
		t.Fatalf("returning to original SHA restored old attempt authority: %+v", task)
	}
	_, admitted, err := f.ledger.SelectQABaseline(owner, nil, nil)
	require(t, err)
	assertEqual(t, admitted, false)
	active, err := f.ledger.ActiveForTask(owner, f.task.ID)
	require(t, err)
	assertEqual(t, active.ID, claim.ID)
	require(t, f.local.FinishQABaseline(owner, run.ID, QABaselineResult{Outcome: QABaselineIncomplete, Message: "Ownership uncertain."}))
	rows, err := f.local.ListQABaselines(PageRequest{})
	require(t, err)
	assertEqual(t, len(rows.Items), 1)
	assertEqual(t, rows.Items[0].Outcome, "")
}

func TestPRObservationCASAndCorruptionLeavePreparedRunFenced(t *testing.T) {
	f := newQALedger(t)
	owner, task, subject := f.task.ProjectID, f.task, f.spec.Subject
	_, run := f.bind(t)
	bundle := f.ready(t, run, subject.Head.SHA)
	next := pendingPull(subject)
	invalid := next
	invalid.Head = "not-a-sha"
	assertError(t, f.local.RecordPRObservation(t.Context(), task, PRObservation{}, invalid, nil), ErrInvalid)
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	assertError(t, f.local.RecordPRObservation(canceled, task, PRObservation{}, next, nil), context.Canceled)
	gone := task
	gone.ID = taskID(99)
	assertError(t, f.local.RecordPRObservation(t.Context(), gone, PRObservation{}, next, nil), ErrNotFound)
	wrong := next
	wrong.PullID++
	assertError(t, f.local.RecordPRObservation(t.Context(), task, PRObservation{}, wrong, nil), ErrConflict)
	require(t, f.local.RecordPRObservation(t.Context(), task, PRObservation{}, next, nil))
	prior, err := f.local.GetPRObservation(owner, task.ID)
	require(t, err)
	closed := next
	closed.State = PRClosed
	require(t, f.local.RecordPRObservation(t.Context(), task, prior, closed, nil))
	_, grant, err := f.local.RecordHarnessLaunch(owner, run.ID, run.Revision, bundle.Revision, "codex", nil)
	assertError(t, err, ErrConflict)
	assertEqual(t, grant, HarnessLaunch{})
	require(t, f.db.Write([]store.Change{{Namespace: prObservationNamespace, Key: buildIndexKey(owner, task.ID), Value: []byte("{}")}},
		[]store.NewEvent{{Namespace: "fixture"}}))
	_, err = f.local.GetPRObservation(owner, task.ID)
	assertError(t, err, store.ErrCorrupt)
	assertError(t, f.local.CheckPRObservation(task, subject), store.ErrCorrupt)
	assertError(t, f.local.RecordPRObservation(t.Context(), task, prior, next, nil), store.ErrCorrupt)
}

func TestPRObservationClosureFencesBaselineBinding(t *testing.T) {
	f := newQALedger(t)
	closed := pendingPull(f.spec.Subject)
	closed.State = PRClosed
	require(t, f.local.RecordPRObservation(t.Context(), f.task, PRObservation{}, closed, nil))
	claim := takeReservation(t, f.ledger, f.task)
	_, err := f.local.BindQABaseline(claim, f.spec)
	assertError(t, err, ErrConflict)
	rows, err := f.local.ListQABaselines(PageRequest{})
	require(t, err)
	assertEqual(t, len(rows.Items), 0)
}

func TestPRObservationRejectsDamagedSourcesAndConflictingIdentity(t *testing.T) {
	for _, bad := range []string{"unknown lifecycle", "bad intake link", "different intake identity", "missing original source",
		"missing automatic source", "new head without source", "revision exhausted"} {
		t.Run(bad, func(t *testing.T) {
			f := newQALedger(t)
			owner, original := f.task.ProjectID, PRSource{Subject: f.spec.Subject}
			first, err := f.local.IntakeExternalReview(t.Context(), owner, original)
			require(t, err)
			task := first.Task
			initial := pendingPull(original.Subject)
			fresh := original
			fresh.Subject.Head.SHA = strings.Repeat("f", 40)
			next := pendingPull(fresh.Subject)
			key := strconv.Itoa(next.Pull.Number)
			damage := func(namespace, key, raw string) {
				t.Helper()
				require(t, f.db.Write([]store.Change{{Namespace: namespace, Key: key, Value: []byte(raw), Delete: raw == ""}},
					[]store.NewEvent{{Namespace: "fixture"}}))
			}
			source := &fresh
			var prior PRObservation
			want := store.ErrCorrupt
			switch bad {
			case "unknown lifecycle":
				next.State = "invalid lifecycle"
				want = ErrInvalid
			case "bad intake link":
				damage(intakeNamespace(owner), key, "{}")
			case "different intake identity":
				next.PullID++
				source = nil
				want = ErrConflict
			case "missing original source":
				damage(intakeSourceNamespace(owner), first.Current.ID, "")
			case "missing automatic source":
				require(t, f.local.RecordPRObservation(t.Context(), task, PRObservation{}, next, &fresh))
				task, err = f.local.GetTask(owner, task.ID)
				require(t, err)
				prior, err = f.local.GetPRObservation(owner, task.ID)
				require(t, err)
				fresh.Context.Body = "Updated once before losing the pinned source."
				require(t, f.local.RecordPRObservation(t.Context(), task, prior, next, &fresh))
				prior, err = f.local.GetPRObservation(owner, task.ID)
				require(t, err)
				// The original and latest source remain intact. The attempt pin is missing.
				damage(prAttemptSourceNamespace, attemptSourceKey(task), strings.Repeat("0", 64))
			case "new head without source":
				source = nil
				want = ErrConflict
			case "revision exhausted":
				task.Revision = math.MaxUint64
				replaceEligibilityTask(t, f.db, task)
				want = ErrConflict
			}
			assertError(t, f.local.RecordPRObservation(t.Context(), task, prior, next, source), want)
			current, err := f.local.GetTask(owner, task.ID)
			require(t, err)
			assertEqual(t, current, task)
			got, err := f.local.GetPRObservation(owner, task.ID)
			require(t, err)
			assertEqual(t, got, prior)
			if prior.State == "" {
				assertEqual(t, current.PR.Revision, initial.Head)
			}
		})
	}
}

func TestPRObservationRetainsOwnedWorkflowAndRejectsDamagedBuildOrigin(t *testing.T) {
	local, db, artifacts, owner, task := workflowFixture(t)
	task = shape(t, local, task)
	task, _ = decide(t, local, task, Release, planArtifact(t, artifacts, task))
	task = advance(t, local, task, StartBuild, task.PR)
	subject := intakeSubject(1)
	task = advance(t, local, task, ReportBuildReady, subject.revision())
	next := pendingPull(subject)
	require(t, local.RecordPRObservation(t.Context(), task, PRObservation{}, next, nil))
	prior, err := local.GetPRObservation(owner, task.ID)
	require(t, err)
	next.Head = strings.Repeat("e", 40)
	require(t, local.RecordPRObservation(t.Context(), task, prior, next, nil))
	current, err := local.GetTask(owner, task.ID)
	require(t, err)
	assertEqual(t, current.PR.Revision, next.Head)
	assertEqual(t, current.DecisionVersion, task.DecisionVersion)
	assertEqual(t, current.Plan, task.Plan)
	prior, err = local.GetPRObservation(owner, task.ID)
	require(t, err)
	current = advance(t, local, current, StartQA, current.PR)
	current = advance(t, local, current, ReportQAFindings, current.PR)
	fromPlan, _ := decide(t, local, current, ReturnToShaping, current.Plan)
	next.Head = strings.Repeat("f", 40)
	require(t, local.RecordPRObservation(t.Context(), fromPlan, prior, next, nil))
	shaping, err := local.GetTask(owner, task.ID)
	require(t, err)
	assertEqual(t, shaping, fromPlan)
	prior, err = local.GetPRObservation(owner, task.ID)
	require(t, err)
	require(t, db.Write([]store.Change{{Namespace: buildLatestNamespace, Key: buildIndexKey(owner, task.ID), Value: []byte("missing")}},
		[]store.NewEvent{{Namespace: "fixture"}}))
	assertError(t, local.RecordPRObservation(t.Context(), shaping, prior, next, nil), store.ErrCorrupt)
}

func TestPRObservationRevokesPublicationAcrossHeadChangesAndPreservesReceipt(t *testing.T) {
	f := newQALedger(t)
	task, verdict := f.verdictFixture(t)
	owner, subject := task.ProjectID, verdict.Attempt.Baseline.Subject
	require(t, f.local.RecordQAVerdict(task, verdict))
	ship, err := f.local.GetTask(owner, task.ID)
	require(t, err)
	assertEqual(t, ship.Phase, PhaseShip)
	report := verdict.Publication(scm.PublishReport)
	review := verdict.Publication(scm.PublishReview)
	require(t, f.local.CommitQADispatch(verdict, report, QADelivery{}, nil, nil, nil))
	dispatched, err := f.local.GetQADelivery(report.ID)
	require(t, err)
	next := PRSource{Subject: subject}
	next.Subject.Head.SHA = strings.Repeat("b", 40)
	require(t, f.local.RecordPRObservation(t.Context(), ship, PRObservation{}, pendingPull(next.Subject), &next))
	b, err := f.local.GetTask(owner, task.ID)
	require(t, err)
	assertEqual(t, b.Status, StatusQueued)
	assertEqual(t, b.Phase, PhaseQA)
	require(t, f.local.RecordQADelivery(verdict, report, dispatched, QADelivery{Dispatched: true, Result: publication.Result{
		ID: report.ID, Status: publication.Confirmed, Receipt: scm.PublicationReceipt{ObjectID: 201, Pull: report.Pull,
			PullID: report.PullID, Head: report.Head, AuthorID: verdict.Scope.AuthorID, Evidence: scm.CreatedPublication}}}))
	confirmed, err := f.local.GetQADelivery(report.ID)
	require(t, err)
	assertEqual(t, confirmed.Result.Receipt.Head, subject.Head)
	assertError(t, f.local.CommitQADispatch(verdict, review, QADelivery{}, nil, nil, nil), ErrQADeliveryRevoked)
	reviewReceipt, err := f.local.GetQADelivery(review.ID)
	require(t, err)
	assertEqual(t, reviewReceipt, QADelivery{})
	// The opaque API can also move back to the historical SHA, but it cannot restore the old attempt.
	a, err := f.local.UpdatePRRevision(owner, task.ID, b.Revision, task.PR)
	require(t, err)
	assertEqual(t, a.PRHeadRevision, a.Revision)
	assertEqual(t, verdict.Attempt.Baseline.matches(a), false)
	_, ok, err := f.ledger.SelectQABaseline(owner, nil, nil)
	require(t, err)
	assertEqual(t, ok, true)
	history, err := f.local.ListQAVerdicts(PageRequest{})
	require(t, err)
	assertEqual(t, len(history.Items), 1)
	assertEqual(t, sameQAVerdict(history.Items[0], verdict), true)
}

func TestPRObservationMergedPullCannotReceiveNewLocalPASS(t *testing.T) {
	f := newQALedger(t)
	task, verdict := f.verdictFixture(t)
	merged := pendingPull(*verdict.Observed)
	merged.State = PRMerged
	merged.Merge.Revision = strings.Repeat("c", 40)
	require(t, f.local.RecordPRObservation(t.Context(), task, PRObservation{}, merged, nil))
	assertError(t, f.local.RecordQAVerdict(task, verdict), ErrConflict)
	current, err := f.local.GetTask(task.ProjectID, task.ID)
	require(t, err)
	assertEqual(t, current, task)
	verdicts, err := f.local.ListQAVerdicts(PageRequest{})
	require(t, err)
	assertEqual(t, len(verdicts.Items), 0)
}

func TestPRObservationDependentStageIndexFaultsFenceBinding(t *testing.T) {
	for _, namespace := range []string{qaCorrectnessIndex, QAApplicability.namespace() + ".latest"} {
		t.Run(namespace, func(t *testing.T) {
			f := newQALedger(t)
			claim := takeReservation(t, f.ledger, f.task)
			require(t, f.db.Write([]store.Change{{Namespace: namespace, Key: buildIndexKey(f.task.ProjectID, f.task.ID), Value: []byte("missing-stage")}},
				[]store.NewEvent{{Namespace: "fixture"}}))
			_, err := f.local.BindQABaseline(claim, f.spec)
			assertError(t, err, store.ErrCorrupt)
			rows, err := f.local.ListQABaselines(PageRequest{})
			require(t, err)
			assertEqual(t, len(rows.Items), 0)
		})
	}
}

type unavailablePRAttemptSource struct{ recordGetter }

func (r unavailablePRAttemptSource) Get(namespace, key string) ([]byte, error) {
	if namespace == prAttemptSourceNamespace {
		return nil, store.ErrClosed
	}
	return r.recordGetter.Get(namespace, key)
}

func TestPRObservationPinnedSourceReadErrorCannotFallBack(t *testing.T) {
	f := newQALedger(t)
	subject := f.spec.Subject
	subject.Head.SHA = strings.Repeat("c", 40)
	next := PRSource{Subject: subject}
	require(t, f.local.RecordPRObservation(t.Context(), f.task, PRObservation{}, pendingPull(subject), &next))
	task, err := f.local.GetTask(f.task.ProjectID, f.task.ID)
	require(t, err)
	err = f.db.ReadRecords(func(view store.RecordView) error {
		source, gaps, err := externalReviewSource(unavailablePRAttemptSource{view}, task, subject)
		if source != nil || len(gaps) != 0 {
			t.Fatalf("storage error reused historical requirements: %+v %v", source, gaps)
		}
		return err
	})
	assertError(t, err, store.ErrClosed)
}

func TestPRCorrectionClosedChangedHeadWaitsForOpenSource(t *testing.T) {
	for _, reopenHead := range []string{"a", "b"} {
		t.Run(reopenHead, func(t *testing.T) {
			f := newQALedger(t)
			task, verdict := f.verdictFixture(t)
			owner, subject := task.ProjectID, verdict.Attempt.Baseline.Subject
			require(t, f.local.RecordQAVerdict(task, verdict))
			ship, err := f.local.GetTask(owner, task.ID)
			require(t, err)
			pending := pendingPull(subject)
			require(t, f.local.RecordPRObservation(t.Context(), ship, PRObservation{}, pending, nil))
			prior, err := f.local.GetPRObservation(owner, task.ID)
			require(t, err)

			closed := pending
			closed.State, closed.Head = PRClosed, strings.Repeat("b", 40)
			invalid := closed
			invalid.DeferredHeadRevision = ship.Revision + 1
			assertError(t, f.local.RecordPRObservation(t.Context(), ship, prior, invalid, nil), ErrInvalid)
			require(t, f.local.RecordPRObservation(t.Context(), ship, prior, closed, nil))
			fenced, err := f.local.GetTask(owner, task.ID)
			require(t, err)
			assertEqual(t, fenced.PR.Revision, closed.Head)
			assertEqual(t, fenced.PRHeadRevision, fenced.Revision)
			assertEqual(t, fenced.Phase, ship.Phase)
			assertEqual(t, fenced.Status, ship.Status)
			assertError(t, f.local.CommitQADispatch(verdict, verdict.Publication(scm.PublishReview), QADelivery{}, nil, nil, nil), ErrQADeliveryRevoked)
			prior, err = f.local.GetPRObservation(owner, task.ID)
			require(t, err)
			assertEqual(t, prior.DeferredHeadRevision, fenced.PRHeadRevision)
			require(t, f.local.RecordPRObservation(t.Context(), fenced, prior, closed, nil))
			repeated, err := f.local.GetPRObservation(owner, task.ID)
			require(t, err)
			assertEqual(t, repeated, prior)
			outage := PRObservation{Pull: pending.Pull, State: PRUnavailable}
			require(t, f.local.RecordPRObservation(t.Context(), fenced, prior, outage, nil))

			local := NewLocal(f.db, func() time.Time { return fixtureTime.Add(time.Minute) })
			prior, err = local.GetPRObservation(owner, task.ID)
			require(t, err)
			assertEqual(t, prior.State, PRUnavailable)
			assertEqual(t, prior.DeferredHeadRevision, fenced.PRHeadRevision)
			source := PRSource{Subject: subject, Context: scm.PullContext{Body: "Requirements from the verified reopening."}}
			source.Subject.Head.SHA = strings.Repeat(reopenHead, 40)
			pending = pendingPull(source.Subject)
			assertError(t, local.RecordPRObservation(t.Context(), fenced, prior, pending, nil), ErrConflict)
			require(t, local.RecordPRObservation(t.Context(), fenced, prior, pending, &source))
			fresh, err := local.GetTask(owner, task.ID)
			require(t, err)
			assertEqual(t, fresh.Phase, PhaseQA)
			assertEqual(t, fresh.Status, StatusQueued)
			assertEqual(t, fresh.PR.Revision, pending.Head)
			assertEqual(t, fresh.DecisionVersion, ship.DecisionVersion)
			assertEqual(t, fresh.PRHeadRevision, fresh.Revision)
			assertEqual(t, fresh.Revision, fenced.Revision+1)
			assertError(t, local.CommitQADispatch(verdict, verdict.Publication(scm.PublishReview), QADelivery{}, nil, nil, nil), ErrQADeliveryRevoked)
			pinned, gaps, err := local.ExternalReviewSource(fresh, source.Subject)
			require(t, err)
			if pinned == nil || pinned.ID != source.key() || len(gaps) != 0 {
				t.Fatalf("fresh QA lacks context from the verified reopening: %+v %q", pinned, gaps)
			}
			history, err := local.ListQAVerdicts(PageRequest{})
			require(t, err)
			assertEqual(t, len(history.Items), 1)
			assertEqual(t, sameQAVerdict(history.Items[0], verdict), true)
		})
	}
}

func TestPRCorrectionMergeEnrichesFactsAcrossOutage(t *testing.T) {
	f := newQALedger(t)
	task := f.task
	now := fixtureTime
	local := NewLocal(f.db, func() time.Time { return now })
	snapshot := func() PRObservation {
		t.Helper()
		got, err := local.GetPRObservation(task.ProjectID, task.ID)
		require(t, err)
		return got
	}
	merged := pendingPull(f.spec.Subject)
	merged.State = PRMerged
	merged.Head = strings.Repeat("b", 40)
	merged.Merge.Revision = strings.Repeat("c", 40)
	require(t, local.RecordPRObservation(t.Context(), task, PRObservation{}, merged, nil))
	first := snapshot()
	assertEqual(t, first.Merge, PRMergeReceipt{Revision: merged.Merge.Revision, ObservedAt: fixtureTime})
	current, err := local.GetTask(task.ProjectID, task.ID)
	require(t, err)
	assertEqual(t, current.PRHeadRevision, current.Revision)
	assertEqual(t, current.PR.Revision, merged.Head)
	assertEqual(t, current.Status, task.Status)
	assertEqual(t, current.Phase, task.Phase)

	now = now.Add(time.Minute)
	outage := PRObservation{Pull: merged.Pull, State: PRUnavailable}
	require(t, local.RecordPRObservation(t.Context(), current, first, outage, nil))
	assertEqual(t, snapshot().Merge, first.Merge)
	known := merged
	known.Merge.MergedAt = fixtureTime.Add(-time.Hour)
	now = now.Add(time.Minute)
	require(t, local.RecordPRObservation(t.Context(), current, snapshot(), known, nil))
	enriched := snapshot()
	assertEqual(t, enriched.Merge, PRMergeReceipt{Revision: merged.Merge.Revision, MergedAt: known.Merge.MergedAt, ObservedAt: fixtureTime})
	assertEqual(t, enriched.ObservedAt, now)

	now = now.Add(time.Minute)
	require(t, local.RecordPRObservation(t.Context(), current, enriched, merged, nil))
	assertEqual(t, snapshot(), enriched)
	conflicting := known
	conflicting.Merge.MergedAt = known.Merge.MergedAt.Add(time.Second)
	assertError(t, local.RecordPRObservation(t.Context(), current, enriched, conflicting, nil), ErrConflict)
	conflicting = known
	conflicting.Merge.Revision = strings.Repeat("d", 40)
	assertError(t, local.RecordPRObservation(t.Context(), current, enriched, conflicting, nil), ErrConflict)
	assertEqual(t, snapshot(), enriched)
}

func TestPRCorrectionRejectsMalformedStoredReopenFence(t *testing.T) {
	f := newQALedger(t)
	task := f.task
	open := pendingPull(f.spec.Subject)
	require(t, f.local.RecordPRObservation(t.Context(), task, PRObservation{}, open, nil))
	ordinary, err := f.local.GetPRObservation(task.ProjectID, task.ID)
	require(t, err)
	assertEqual(t, ordinary.DeferredHeadRevision, uint64(0))

	closed := ordinary
	closed.State = PRClosed
	closed.DeferredHeadRevision = 1
	unknownPull := ordinary
	unknownPull.State, unknownPull.PullID, unknownPull.Head, unknownPull.Base = PRUnavailable, 0, "", ""
	unknownPull.DeferredHeadRevision = 2
	openFence := ordinary
	openFence.DeferredHeadRevision = 2
	mergedFence := unknownPull
	mergedFence.PullID = ordinary.PullID
	mergedFence.Merge = PRMergeReceipt{Revision: strings.Repeat("e", 40), ObservedAt: fixtureTime}
	for _, bad := range []PRObservation{closed, unknownPull, openFence, mergedFence} {
		data, err := json.Marshal(bad)
		require(t, err)
		require(t, f.db.Write([]store.Change{{Namespace: prObservationNamespace,
			Key: buildIndexKey(task.ProjectID, task.ID), Value: data}}, []store.NewEvent{{Namespace: "fixture"}}))
		_, err = f.local.GetPRObservation(task.ProjectID, task.ID)
		assertError(t, err, store.ErrCorrupt)
	}
}

func TestPRCorrectionReopenFenceMatchesOwningHeadGeneration(t *testing.T) {
	f := newQALedger(t)
	task := f.task
	owner := task.ProjectID
	closed := pendingPull(f.spec.Subject)
	closed.State, closed.Head = PRClosed, strings.Repeat("b", 40)
	require(t, f.local.RecordPRObservation(t.Context(), task, PRObservation{}, closed, nil))
	fenced, err := f.local.GetTask(owner, task.ID)
	require(t, err)
	prior, err := f.local.GetPRObservation(owner, task.ID)
	require(t, err)

	writeObservation := func(obs PRObservation) {
		t.Helper()
		data, err := json.Marshal(obs)
		require(t, err)
		require(t, f.db.Write([]store.Change{{Namespace: prObservationNamespace,
			Key: buildIndexKey(owner, task.ID), Value: data}}, []store.NewEvent{{Namespace: "fixture"}}))
	}
	future := prior
	future.DeferredHeadRevision = fenced.PRHeadRevision + 1
	writeObservation(future)
	source := PRSource{Subject: f.spec.Subject}
	open := pendingPull(source.Subject)
	assertError(t, f.local.RecordPRObservation(t.Context(), fenced, future, open, &source), store.ErrCorrupt)
	current, err := f.local.GetTask(owner, task.ID)
	require(t, err)
	assertEqual(t, current, fenced)
	retained, err := f.local.GetPRObservation(owner, task.ID)
	require(t, err)
	assertEqual(t, retained, future)

	writeObservation(prior)
	manual, err := f.local.UpdatePRRevision(owner, task.ID, fenced.Revision, task.PR)
	require(t, err)
	if manual.PRHeadRevision <= prior.DeferredHeadRevision {
		t.Fatalf("manual head update failed to supersede the prior closed generation: %+v %+v", manual, prior)
	}
	require(t, f.local.RecordPRObservation(t.Context(), manual, prior, open, &source))
	current, err = f.local.GetTask(owner, task.ID)
	require(t, err)
	assertEqual(t, current, manual)
	retained, err = f.local.GetPRObservation(owner, task.ID)
	require(t, err)
	assertEqual(t, retained.State, PRPending)
	assertEqual(t, retained.DeferredHeadRevision, uint64(0))
}
