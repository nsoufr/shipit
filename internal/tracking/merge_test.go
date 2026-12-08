package tracking

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/scm"
	"github.com/contribyard/shipit/internal/store"
)

var mergeFixtureScope = scm.PublicationScope{Provider: "github", Endpoint: "https://api.github.com", AuthorID: 17}

func TestMergeJournalOneShotAndTerminalReceipts(t *testing.T) {
	local, db := backendFixture(t)
	owner := projectID(1)
	createProject(t, local, owner)
	pull := intakeSubject(7)
	intent := MergeReceipt{ProjectID: owner, Pull: pull.Pull, Head: pull.Head.SHA, PullID: pull.ID, Scope: mergeFixtureScope}
	load := func() MergeAuthority {
		a, err := local.LoadMergeAuthority(owner, pull.Pull, "")
		require(t, err)
		return a
	}
	begin := func(i MergeReceipt, a MergeAuthority, observed PRMergeReceipt, closed bool) (MergeReceipt, bool, error) {
		return local.BeginMerge(t.Context(), i, pull, nil, a, observed, 0, closed)
	}
	_, err := local.LoadMergeAuthority(owner, pull.Pull, TaskID(strings.Repeat("e", 32)))
	assertError(t, err, ErrConflict)
	firstAuthority := load()
	block, grant, err := begin(intent, firstAuthority, PRMergeReceipt{}, false)
	require(t, err)
	assertEqual(t, grant, false)
	assertEqual(t, block.Status, MergeLocalBlock)
	assertEqual(t, block.Gates[0].State, scm.MergeMissing)
	intent.Force = true
	closed, grant, err := begin(intent, load(), PRMergeReceipt{}, true)
	require(t, err)
	assertEqual(t, grant, false)
	assertEqual(t, closed.Gates[len(closed.Gates)-1].Name, "open_pull")
	assertEqual(t, closed.Gates[0].Bypassed, false)

	before := load()
	c := make(chan MergeReceipt, 8)
	var workers sync.WaitGroup
	for range cap(c) {
		workers.Go(func() {
			receipt, send, err := begin(intent, before, PRMergeReceipt{}, false)
			if err != nil {
				t.Errorf("begin: %v", err)
			} else if send {
				c <- receipt
			}
		})
	}
	workers.Wait()
	close(c)
	if len(c) != 1 {
		t.Fatalf("one user intent version must obtain one write: %d", len(c))
	}
	dispatched := <-c
	assertEqual(t, dispatched.Status, MergeUncertain)
	assertEqual(t, dispatched.Gates[0].Bypassed, true)
	assertEqual(t, dispatched.TaskID, TaskID(""))
	rejected, err := local.FinishMerge(dispatched, "", scm.Permission, 403, true)
	require(t, err)
	assertEqual(t, rejected.Status, MergeRejected)
	assertEqual(t, rejected.HTTPStatus, 403)
	_, grant, err = begin(intent, before, PRMergeReceipt{}, false)
	require(t, err)
	assertEqual(t, grant, false)
	dispatched, grant, err = begin(intent, load(), PRMergeReceipt{}, false)
	require(t, err)
	assertEqual(t, grant, true)
	lost, err := local.FinishMerge(dispatched, "", scm.Transport, 0, false)
	require(t, err)
	_, err = local.FinishMerge(dispatched, "", scm.Transport, 0, false)
	assertError(t, err, ErrConflict)
	repeated, grant, err := begin(intent, load(), PRMergeReceipt{}, false)
	require(t, err)
	assertEqual(t, grant, false)
	assertEqual(t, repeated.Version, lost.Version)
	wrongID := intent
	wrongID.PullID++
	_, _, err = begin(wrongID, load(), PRMergeReceipt{}, false)
	assertError(t, err, ErrConflict)
	observation := PRMergeReceipt{Revision: strings.Repeat("c", 40)}
	require(t, local.ReconcileMerge(lost, observation, 31))
	after := load().Prior
	assertEqual(t, after.Merged(), true)
	assertEqual(t, after.Status, MergeUncertain)
	assertEqual(t, after.ResultRevision, "")
	assertEqual(t, after.MergerID, int64(31))
	if after.Observation.ObservedAt.IsZero() || !after.Observation.MergedAt.IsZero() {
		t.Fatal("missing provider time was fabricated")
	}
	observation.MergedAt = fixtureTime.Add(-time.Hour)
	require(t, local.ReconcileMerge(after, observation, 31))
	require(t, local.ReconcileMerge(after, observation, 31))
	require(t, local.ReconcileMerge(after, observation, 0))
	_, _, err = begin(intent, load(), PRMergeReceipt{Revision: strings.Repeat("d", 40)}, true)
	assertError(t, err, ErrConflict)

	page, err := local.ListMerges(owner, PageRequest{})
	require(t, err)
	assertEqual(t, len(page.Items), 1)
	assertEqual(t, page.Items[0].Observation.ObservedAt, after.Observation.ObservedAt)
	assertEqual(t, page.Items[0].Observation.MergedAt, observation.MergedAt)
	events, err := db.Events(0, 100)
	require(t, err)
	var count int
	for _, event := range events {
		if event.Namespace == mergeAudit {
			count++
		}
	}
	assertEqual(t, count, 8)
}

func TestMergeJournalFencesTaskOwnershipAndApprovedHead(t *testing.T) {
	for _, scenario := range []string{"normal passes", "stale decision", "stopped", "active", "head moved", "prior observation",
		"missing proof", "corrupt proof", "linked identity mismatch", "corrupt intake", "cancelled", "outage"} {
		t.Run(scenario, func(t *testing.T) {
			f := newQALedger(t)
			task, verdict := f.verdictFixture(t)
			pull := *verdict.Observed
			if scenario != "active" {
				require(t, f.local.RecordQAVerdict(task, verdict))
			}
			a, err := f.local.LoadMergeAuthority(task.ProjectID, pull.Pull, "")
			require(t, err)
			intent := MergeReceipt{ProjectID: task.ProjectID, Pull: pull.Pull, Head: pull.Head.SHA, PullID: pull.ID, Scope: mergeFixtureScope}
			ctx := t.Context()
			var wantErr error
			var wantState = MergeLocalBlock
			switch scenario {
			case "normal passes":
				wantState = MergeUncertain
			case "stale decision", "stopped":
				decide(t, f.local, a.Task, Stop, PlanVersion{})
				intent.Force = true
				wantErr = ErrConflict
				if scenario == "stopped" {
					a, err = f.local.LoadMergeAuthority(task.ProjectID, pull.Pull, "")
					require(t, err)
				}
			case "active":
				f2 := newQALedger(t)
				f2.bind(t)
				a, err = f2.local.LoadMergeAuthority(f2.task.ProjectID, f2.spec.Subject.Pull, "")
				require(t, err)
				f = f2
				intent.ProjectID = f2.task.ProjectID
				intent.Force = true
				wantErr = ErrConflict
			case "head moved":
				latest := pull
				latest.Head.SHA = strings.Repeat("d", 40)
				source := PRSource{Subject: latest, Context: scm.PullContext{Title: "Latest"}}
				require(t, f.local.RecordPRObservation(t.Context(), a.Task, a.Observation, pendingPull(latest), &source))
				wantErr = ErrConflict
			case "prior observation":
				stale := pendingPull(pull)
				require(t, f.local.RecordPRObservation(t.Context(), a.Task, a.Observation, stale, nil))
				wantErr = ErrConflict
			case "missing proof", "corrupt proof":
				key := string(verdict.Attempt.Baseline.RunID)
				change := store.Change{Namespace: qaVerdictNamespace, Key: key, Delete: true}
				if scenario == "corrupt proof" {
					change.Delete, change.Value, wantErr = false, []byte("{}"), store.ErrCorrupt
				}
				require(t, f.db.Write([]store.Change{change}, []store.NewEvent{{Namespace: "fixture"}}))
			case "linked identity mismatch":
				source := PRSource{Subject: pull, Context: scm.PullContext{Title: "Linked"}}
				_, err := f.local.IntakeExternalReview(t.Context(), task.ProjectID, source)
				require(t, err)
				intent.PullID++
				wantErr = ErrConflict
			case "corrupt intake":
				require(t, f.db.Write([]store.Change{{Namespace: intakeNamespace(task.ProjectID), Key: mergeKey(pull.Pull), Value: []byte("{}")}}, []store.NewEvent{{Namespace: "fixture"}}))
				wantErr = store.ErrCorrupt
			case "cancelled":
				canceled, cancel := context.WithCancel(ctx)
				cancel()
				ctx, wantErr = canceled, context.Canceled
			case "outage":
				require(t, f.db.Close())
				wantErr = store.ErrClosed
			}
			saved, send, err := f.local.BeginMerge(ctx, intent, pull, nil, a, PRMergeReceipt{}, 0, false)
			if wantErr != nil {
				assertError(t, err, wantErr)
				assertEqual(t, send, false)
				return
			}
			require(t, err)
			assertEqual(t, saved.Status, wantState)
			assertEqual(t, saved.TaskID, task.ID)
			if scenario == "normal passes" {
				assertEqual(t, send, true)
				assertEqual(t, saved.Gates[0].State, scm.MergePassed)
				decide(t, f.local, a.Task, Stop, PlanVersion{})
				fact := PRMergeReceipt{Revision: strings.Repeat("c", 40)}
				require(t, f.local.ReconcileMerge(saved, fact, 36))
				result, err := f.local.FinishMerge(saved, strings.Repeat("d", 40), "", 0, false)
				require(t, err)
				assertEqual(t, result.Status, MergeConfirmed)
				assertEqual(t, result.MergerID, int64(36))
				assertEqual(t, result.ConflictingEvidence(), true)
				current, err := f.local.GetTask(task.ProjectID, task.ID)
				require(t, err)
				assertEqual(t, current.Stopped, true)
				assertEqual(t, current.Phase, PhaseShip)
			}
		})
	}
}

func TestMergeJournalValidationAndAlreadyMerged(t *testing.T) {
	local, db := backendFixture(t)
	owner := projectID(1)
	createProject(t, local, owner)
	pull := intakeSubject(7)
	m := MergeReceipt{ProjectID: owner, Pull: pull.Pull, Head: pull.Head.SHA, PullID: pull.ID, Scope: mergeFixtureScope}
	fact := PRMergeReceipt{Revision: strings.Repeat("d", 40), MergedAt: fixtureTime}
	saved, grant, err := local.BeginMerge(t.Context(), m, pull, nil, MergeAuthority{}, fact, 22, true)
	require(t, err)
	assertEqual(t, grant, false)
	assertEqual(t, saved.Status, MergeObserved)
	assertEqual(t, saved.Merged(), true)
	assertEqual(t, saved.ResultRevision, "")
	require(t, local.ReconcileMerge(MergeReceipt{ProjectID: owner, Pull: pull.Pull}, fact, 22))
	m.Scope.AuthorID++
	_, _, err = local.BeginMerge(t.Context(), m, pull, nil, MergeAuthority{}, fact, 22, true)
	assertError(t, err, ErrConflict)

	change := func(row MergeReceipt) {
		data, err := json.Marshal(row)
		require(t, err)
		require(t, db.Write([]store.Change{{Namespace: mergeNamespace(owner), Key: mergeKey(m.Pull), Value: data}}, []store.NewEvent{{Namespace: "fixture"}}))
	}
	other := saved
	other.Pull.Repository.ID++
	change(other)
	_, err = local.LoadMergeAuthority(owner, m.Pull, "")
	assertError(t, err, ErrConflict)
	badResult := saved
	badResult.Status = "fictional"
	change(badResult)
	_, err = local.LoadMergeAuthority(owner, m.Pull, "")
	assertError(t, err, store.ErrCorrupt)
	_, _, err = local.BeginMerge(t.Context(), m, pull, nil, MergeAuthority{}, fact, 22, true)
	assertError(t, err, store.ErrCorrupt)
	_, err = local.FinishMerge(m, "", scm.Transport, 0, false)
	assertError(t, err, store.ErrCorrupt)
	assertEqual(t, MergeReceipt{}.Valid(), false)
	_, _, err = mergeWrite(MergeReceipt{})
	assertError(t, err, ErrInvalid)
	exhausted := saved
	exhausted.Status, exhausted.Observation, exhausted.MergerID, exhausted.Version = MergeLocalBlock, PRMergeReceipt{}, 0, math.MaxUint64
	change(exhausted)
	a, err := local.LoadMergeAuthority(owner, m.Pull, "")
	require(t, err)
	m.Scope = saved.Scope
	_, _, err = local.BeginMerge(t.Context(), m, pull, nil, a, PRMergeReceipt{}, 0, false)
	assertError(t, err, ErrConflict)
	wrong, err := local.ListMerges(owner, PageRequest{Cursor: "00"})
	if !errors.Is(err, ErrInvalid) || len(wrong.Items) != 0 {
		t.Fatalf("invalid merge cursor accepted: %+v %v", wrong, err)
	}
}

func TestMergeGateRequiresLivePinnedSource(t *testing.T) {
	for _, scenario := range []string{"pinned unchanged", "different head evidence", "provider context drift", "same-head base drift", "source unavailable", "damaged stage", "damaged baseline"} {
		t.Run(scenario, func(t *testing.T) {
			f := newQALedger(t)
			source := PRSource{Subject: f.spec.Subject, Context: scm.PullContext{Title: "Pinned", Body: "Original requirements"}}
			intake, err := f.local.IntakeExternalReview(t.Context(), f.task.ProjectID, source)
			require(t, err)
			// Give the existing legacy test fixture a pinned source through its
			// explicit external retry decision, leaving its original report intact.
			task := advance(t, f.local, f.task, StartQA, f.task.PR)
			task = advance(t, f.local, task, ReportQAIncomplete, task.PR)
			task, _, err = f.local.RecordHumanDecision(task.ProjectID, task.ID, task.Revision, DecisionInput{
				Action: RetryQA, Actor: "Operator", PR: task.PR, PRSource: intake.Current.ID,
			})
			require(t, err)
			f.task, f.spec.DecisionVersion = task, task.DecisionVersion
			task, verdict := f.verdictFixture(t)
			require(t, f.local.RecordQAVerdict(task, verdict))
			authority, err := f.local.LoadMergeAuthority(task.ProjectID, source.Subject.Pull, "")
			require(t, err)
			want, wantErr := scm.MergePassed, error(nil)
			observed := source.Context
			switch scenario {
			case "different head evidence":
				source.Subject.Head.SHA = strings.Repeat("e", 40)
				want = scm.MergeMissing
			case "provider context drift":
				observed.Body, want = "Same-head updated requirements", scm.MergeMissing
			case "same-head base drift":
				pr := pendingPull(source.Subject)
				pr.Base = strings.Repeat("b", 40)
				require(t, f.local.RecordPRObservation(t.Context(), authority.Task, authority.Observation, pr, nil))
				want = scm.MergeMissing
			case "source unavailable":
				require(t, f.db.Write([]store.Change{{Namespace: intakeSourceNamespace(task.ProjectID), Key: intake.Current.ID, Delete: true}},
					[]store.NewEvent{{Namespace: "fixture"}}))
				wantErr = store.ErrCorrupt
			case "damaged stage", "damaged baseline":
				namespace := qaCorrectnessIndex
				if scenario == "damaged baseline" {
					namespace = qaBaselineIndex
				}
				require(t, f.db.Write([]store.Change{{Namespace: namespace, Key: buildIndexKey(task.ProjectID, task.ID), Value: []byte("invalid-run")}},
					[]store.NewEvent{{Namespace: "fixture"}}))
				wantErr = store.ErrCorrupt
			}
			err = f.db.ReadRecords(func(view store.RecordView) error {
				result, err := mergeQAGate(view, authority.Task, source.Subject, &observed)
				if wantErr == nil {
					assertEqual(t, result, want)
				}
				return err
			})
			if wantErr == nil {
				require(t, err)
			} else {
				assertError(t, err, wantErr)
			}
		})
	}
}

func TestMergeLedgerFaultsAndCursor(t *testing.T) {
	for _, scenario := range []string{"multiple linked tasks", "corrupt observation", "wrong linked pull", "bad clock", "pagination", "retains time"} {
		t.Run(scenario, func(t *testing.T) {
			local, db := backendFixture(t)
			owner := projectID(1)
			createProject(t, local, owner)
			subject := intakeSubject(7)
			intent := MergeReceipt{ProjectID: owner, Pull: subject.Pull, Head: subject.Head.SHA, PullID: subject.ID, Scope: mergeFixtureScope}
			source := PRSource{Subject: subject, Context: scm.PullContext{Title: "Original"}}
			if scenario == "bad clock" {
				local = NewLocal(db, func() time.Time { return time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC) })
				_, sent, err := local.BeginMerge(t.Context(), intent, subject, nil, MergeAuthority{}, PRMergeReceipt{}, 0, false)
				if err == nil || sent {
					t.Fatal("invalid timestamp obtained a dispatch grant")
				}
				return
			}
			if scenario == "pagination" || scenario == "retains time" {
				_, _, err := local.BeginMerge(t.Context(), intent, subject, nil, MergeAuthority{},
					PRMergeReceipt{Revision: subject.Head.SHA, MergedAt: fixtureTime}, 5, true)
				require(t, err)
				second := intakeSubject(8)
				other := intent
				other.Pull, other.PullID = second.Pull, second.ID
				_, _, err = local.BeginMerge(t.Context(), other, second, nil, MergeAuthority{}, PRMergeReceipt{}, 0, true)
				require(t, err)
				first, err := local.ListMerges(owner, PageRequest{Limit: 1})
				require(t, err)
				next, err := local.ListMerges(owner, PageRequest{Cursor: first.NextCursor})
				require(t, err)
				assertEqual(t, len(next.Items), 1)
				assertEqual(t, next.Items[0].Pull, second.Pull)
				require(t, local.ReconcileMerge(first.Items[0], PRMergeReceipt{Revision: subject.Head.SHA}, 0))
				return
			}
			intake, err := local.IntakeExternalReview(t.Context(), owner, source)
			require(t, err)
			authority, err := local.LoadMergeAuthority(owner, subject.Pull, "")
			require(t, err)
			switch scenario {
			case "multiple linked tasks":
				_, err = local.CreateExternalReview(owner, NewTask{Title: "Duplicate fixture"}, subject.revision())
				require(t, err)
				_, err = local.LoadMergeAuthority(owner, subject.Pull, "")
				assertError(t, err, ErrConflict)
				_, _, err = local.BeginMerge(t.Context(), intent, subject, nil, authority, PRMergeReceipt{}, 0, false)
				assertError(t, err, ErrConflict)
			case "corrupt observation":
				require(t, db.Write([]store.Change{{Namespace: prObservationNamespace, Key: buildIndexKey(owner, intake.Task.ID), Value: []byte("{}")}},
					[]store.NewEvent{{Namespace: "fixture"}}))
				_, _, err = local.BeginMerge(t.Context(), intent, subject, nil, authority, PRMergeReceipt{}, 0, false)
				assertError(t, err, store.ErrCorrupt)
			case "wrong linked pull":
				intent.PullID++
				_, _, err = local.BeginMerge(t.Context(), intent, subject, nil, authority, PRMergeReceipt{}, 0, false)
				assertError(t, err, ErrConflict)
			}
		})
	}
}
