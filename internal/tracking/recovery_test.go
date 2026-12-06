package tracking

import (
	"context"
	"encoding/json"
	"math"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/store"
)

func recoveryFixtureWrite(t *testing.T, db *store.Store, changes ...store.Change) {
	t.Helper()
	require(t, db.Write(changes, []store.NewEvent{{Namespace: "recovery.fixture"}}))
}

func intendFixtureRun(t *testing.T, local *Local, claim Reservation) Run {
	t.Helper()
	run := bindFixtureRun(t, local, claim)
	run, grant, err := local.RecordLaunchIntent(claim.ProjectID, run.ID, run.Revision, nil)
	require(t, err)
	assertEqual(t, grant, true)
	return run
}

func recoveryReceipt(t *testing.T, local *Local, claim Reservation) RecoveryReceipt {
	t.Helper()
	receipt, err := local.GetRecoveryReceipt(claim.ProjectID, claim.ID)
	require(t, err)
	return receipt
}

func TestExecutionRecoveryPreservesWorkflowAndIndependentClocks(t *testing.T) {
	local, db, ledger, task, claim := runFixture(t)
	future := NewLocal(db, func() time.Time { return fixtureTime.Add(time.Hour) })
	prepared := bindFixtureRun(t, future, claim)
	other := createTask(t, local, task.ProjectID)
	uncertain := takeReservation(t, ledger, other)
	intent := intendFixtureRun(t, future, uncertain)
	later, err := local.UpdateTask(task.ProjectID, task.ID, task.Revision, TaskDraft{Title: "Edited after binding"})
	require(t, err)

	before := inboxEvents(t, db)
	at := fixtureTime.Add(-time.Hour)
	recovering := NewLocal(db, func() time.Time { return at.In(time.FixedZone("fixture", 3600)) })
	require(t, recovering.RecoverInterruptedExecutions(t.Context()))
	first := RecoveryReceipt{ProjectID: task.ProjectID, TaskID: task.ID, TaskRevision: task.Revision, ClaimID: claim.ID,
		RunID: prepared.ID, Disposition: RecoveryNoLaunch, ObservedAt: at}
	second := RecoveryReceipt{ProjectID: other.ProjectID, TaskID: other.ID, TaskRevision: other.Revision, ClaimID: uncertain.ID,
		RunID: intent.ID, InboxID: InboxID(uncertain.ID), Disposition: RecoveryUncertain, ObservedAt: at}
	assertEqual(t, recoveryReceipt(t, recovering, claim), first)
	assertEqual(t, recoveryReceipt(t, recovering, uncertain), second)
	released, err := ledger.Release(claim.ProjectID, claim.ID, 2, "read prior release")
	require(t, err)
	assertEqual(t, released.ReleasedAt, fixtureTime)
	assertEqual(t, released.ReleasedBy, recoveryActor)
	current, err := local.GetTask(task.ProjectID, task.ID)
	require(t, err)
	assertEqual(t, current, later)
	current, err = local.GetTask(other.ProjectID, other.ID)
	require(t, err)
	assertEqual(t, current, other)
	expectRunIntentError(t, recovering, task.ProjectID, prepared.ID, prepared.Revision, nil, ErrConflict)
	run, grant, err := recovering.RecordLaunchIntent(other.ProjectID, intent.ID, intent.Revision, nil)
	require(t, err)
	assertEqual(t, run, intent)
	assertEqual(t, grant, false)
	active, err := ledger.ActiveForTask(other.ProjectID, other.ID)
	require(t, err)
	assertEqual(t, active, uncertain)
	entry, err := local.GetInboxEntry(other.ProjectID, second.InboxID)
	require(t, err)
	assertEqual(t, entry.Provenance.Reference, string(intent.ID))
	assertEqual(t, entry.CreatedAt, at)
	assertEqual(t, entry.Kind, InboxInterruptedRun)
	events := inboxEvents(t, db)[len(before):]
	assertEqual(t, len(events), 4)
	var receipts []RecoveryReceipt
	for i := 1; i < len(events); i += 2 {
		event := events[i]
		assertEqual(t, event.Namespace, recoveryNamespace)
		var receipt RecoveryReceipt
		require(t, json.Unmarshal(event.Data, &receipt))
		if receipt == first {
			assertEqual(t, events[i-1].Namespace, fixtureAudit)
		} else {
			assertEqual(t, events[i-1].Namespace, "inbox")
		}
		receipts = append(receipts, receipt)
	}
	if !slices.Contains(receipts, first) || !slices.Contains(receipts, second) {
		t.Fatalf("missing recovery evidence: %+v", receipts)
	}

	_, err = local.AcknowledgeInboxEntry(other.ProjectID, entry.ID, entry.Revision, "operator")
	require(t, err)
	before = inboxEvents(t, db)
	require(t, runReadOnly(t, db).RecoverInterruptedExecutions(t.Context()))
	assertEqual(t, inboxEvents(t, db), before)
	assertEqual(t, recoveryReceipt(t, local, uncertain), second)

	// Historical receipt and run remain readable after explicit slot
	// relinquishment and a successor reservation in the local ledger.
	_, err = ledger.Release(other.ProjectID, uncertain.ID, uncertain.Revision, "fixture reconciliation")
	require(t, err)
	successor := takeReservation(t, ledger, other)
	assertEqual(t, recoveryReceipt(t, local, uncertain), second)
	require(t, local.RecoverInterruptedExecutions(t.Context()))
	assertEqual(t, recoveryReceipt(t, local, successor).Disposition, RecoveryNoLaunch)
	assertEqual(t, recoveryReceipt(t, local, uncertain), second)
}

func TestExecutionRecoveryBoundedPagesIgnoreUnrelatedRecords(t *testing.T) {
	local, db := backendFixture(t)
	owner := projectID(1)
	enableReservations(t, local, owner)
	ledger := local.Reservations(reservationSettings(t, `{"version":1,"project_concurrency":101}`))
	var claims []Reservation
	for i := 0; i <= MaxPageSize; i++ {
		claims = append(claims, takeReservation(t, ledger, createTask(t, local, owner)))
	}
	unrelated := createTask(t, local, owner)
	recoveryFixtureWrite(t, db,
		store.Change{Namespace: taskNamespace(owner), Key: string(unrelated.ID), Value: []byte("corrupt unrelated task")},
		store.Change{Namespace: runNamespace(owner), Key: string(runIDForClaim(ClaimID(taskID(1)))), Value: []byte("corrupt unrelated run")},
	)
	require(t, local.RecoverInterruptedExecutions(t.Context()))
	for _, claim := range claims {
		receipt := recoveryReceipt(t, local, claim)
		assertEqual(t, receipt.Disposition, RecoveryNoLaunch)
		assertEqual(t, receipt.RunID, RunID(""))
		_, err := ledger.ActiveForTask(owner, claim.TaskID)
		assertError(t, err, ErrNotFound)
	}
}

func TestExecutionRecoveryPartialPassReopenAndReplay(t *testing.T) {
	path := filepath.Join(t.TempDir(), "recovery.db")
	db := openFixture(t, path)
	clock := func() time.Time { return fixtureTime }
	local := NewLocal(db, clock)
	owner := projectID(1)
	enableReservations(t, local, owner)
	settings := reservationSettings(t, "")
	ledger := local.Reservations(settings)
	claims := []Reservation{
		takeReservation(t, ledger, createTask(t, local, owner)),
		takeReservation(t, ledger, createTask(t, local, owner)),
	}
	slices.SortFunc(claims, func(a, b Reservation) int { return strings.Compare(string(a.TaskID), string(b.TaskID)) })
	intended := intendFixtureRun(t, local, claims[1])
	index := store.Change{Namespace: runBindingNamespace(owner), Key: string(claims[1].ID)}
	remove := index
	remove.Delete = true
	recoveryFixtureWrite(t, db, remove)
	assertError(t, local.RecoverInterruptedExecutions(t.Context()), store.ErrCorrupt)
	first := recoveryReceipt(t, local, claims[0])
	_, err := local.GetRecoveryReceipt(owner, claims[1].ID)
	assertError(t, err, ErrNotFound)
	active, err := ledger.ActiveForTask(owner, claims[1].TaskID)
	require(t, err)
	assertEqual(t, active, claims[1])
	require(t, db.Close())

	db = openFixture(t, path)
	local = NewLocal(db, clock)
	index.Value = []byte(intended.ID)
	recoveryFixtureWrite(t, db, index)
	before := inboxEvents(t, db)
	// Discard a successful pass result to model loss of the caller's response.
	_ = local.RecoverInterruptedExecutions(t.Context())
	second := recoveryReceipt(t, local, claims[1])
	assertEqual(t, second.Disposition, RecoveryUncertain)
	assertEqual(t, second.RunID, intended.ID)
	after := inboxEvents(t, db)
	assertEqual(t, len(after), len(before)+2)
	require(t, db.Close())

	db = openFixture(t, path)
	local = runReadOnly(t, db)
	require(t, local.RecoverInterruptedExecutions(t.Context()))
	assertEqual(t, recoveryReceipt(t, local, claims[0]), first)
	assertEqual(t, recoveryReceipt(t, local, claims[1]), second)
	assertEqual(t, inboxEvents(t, db), after)
}

func TestExecutionRecoveryCASAgainstIntentBindingAndSuccessor(t *testing.T) {
	for _, winner := range []string{"intent", "binding", "successor"} {
		t.Run(winner, func(t *testing.T) {
			local, db, ledger, task, claim := runFixture(t)
			owner := task.ProjectID
			var prepared, winningRun Run
			var successor Reservation
			var winnerEvents []store.Event
			if winner == "intent" {
				prepared = bindFixtureRun(t, local, claim)
			}
			racing := NewLocal(db, func() time.Time {
				switch winner {
				case "intent":
					var grant bool
					var err error
					winningRun, grant, err = local.RecordLaunchIntent(owner, prepared.ID, prepared.Revision, nil)
					require(t, err)
					assertEqual(t, grant, true)
				case "binding":
					winningRun = bindFixtureRun(t, local, claim)
				case "successor":
					_, err := ledger.Release(owner, claim.ID, claim.Revision, "operator")
					require(t, err)
					successor = takeReservation(t, ledger, task)
				}
				winnerEvents = inboxEvents(t, db)
				return fixtureTime
			})
			assertError(t, racing.RecoverInterruptedExecutions(t.Context()), ErrConflict)
			assertEqual(t, inboxEvents(t, db), winnerEvents)
			_, err := local.GetRecoveryReceipt(owner, claim.ID)
			assertError(t, err, ErrNotFound)
			active, err := ledger.ActiveForTask(owner, task.ID)
			require(t, err)
			if winner == "successor" {
				assertEqual(t, active, successor)
				return
			}
			assertEqual(t, active, claim)
			run, err := local.GetRun(owner, winningRun.ID)
			require(t, err)
			assertEqual(t, run, winningRun)
			require(t, local.RecoverInterruptedExecutions(t.Context()))
			receipt := recoveryReceipt(t, local, claim)
			if winner == "intent" {
				assertEqual(t, receipt.Disposition, RecoveryUncertain)
			} else {
				assertEqual(t, receipt.Disposition, RecoveryNoLaunch)
			}
		})
	}
	t.Run("recovery wins", func(t *testing.T) {
		local, db, _, task, claim := runFixture(t)
		prepared := bindFixtureRun(t, local, claim)
		launching := NewLocal(db, func() time.Time {
			require(t, local.RecoverInterruptedExecutions(t.Context()))
			return fixtureTime
		})
		expectRunIntentError(t, launching, task.ProjectID, prepared.ID, prepared.Revision, nil, ErrConflict)
		assertEqual(t, recoveryReceipt(t, local, claim).Disposition, RecoveryNoLaunch)
		preserved, err := local.GetRun(task.ProjectID, prepared.ID)
		require(t, err)
		assertEqual(t, preserved, prepared)
	})
}

func TestExecutionRecoveryRejectsActiveLedgerAndRunCorruption(t *testing.T) {
	for _, damage := range []string{"head", "missing active index", "bad active index", "missing run lookup", "dangling run lookup", "missing decision", "exhausted generation"} {
		t.Run(damage, func(t *testing.T) {
			local, db, ledger, task, claim := runFixture(t)
			owner := task.ProjectID
			var change store.Change
			want := store.ErrCorrupt
			switch damage {
			case "head":
				change = store.Change{Namespace: reservationHeadNamespace, Key: reservationHeadKey, Value: []byte(`{}`)}
			case "missing active index":
				change = store.Change{Namespace: reservationActiveNamespace, Key: reservationActiveKey(owner, task.ID), Delete: true}
			case "bad active index":
				change = store.Change{Namespace: reservationActiveNamespace, Key: reservationActiveKey(owner, task.ID), Value: []byte("not a claim")}
			case "missing run lookup":
				intendFixtureRun(t, local, claim)
				change = store.Change{Namespace: runBindingNamespace(owner), Key: string(claim.ID), Delete: true}
			case "dangling run lookup":
				change = store.Change{Namespace: runBindingNamespace(owner), Key: string(claim.ID), Value: []byte(runIDForClaim(claim.ID))}
			case "missing decision":
				// A real stop creates new current decision evidence after the claim.
				_, decision, err := local.RecordHumanDecision(owner, task.ID, task.Revision, DecisionInput{Action: Stop, Actor: "operator"})
				require(t, err)
				change = store.Change{Namespace: decisionNamespace(owner, task.ID), Key: versionKey(decision.Version), Delete: true}
			case "exhausted generation":
				value, err := json.Marshal(reservationHead{Generation: math.MaxUint64, Active: 1, UpdatedAt: fixtureTime})
				require(t, err)
				change = store.Change{Namespace: reservationHeadNamespace, Key: reservationHeadKey, Value: value}
				want = ErrConflict
			}
			recoveryFixtureWrite(t, db, change)
			before := inboxEvents(t, db)
			attempt := runReadOnly(t, db)
			if damage == "exhausted generation" {
				attempt = local
			}
			assertError(t, attempt.RecoverInterruptedExecutions(t.Context()), want)
			assertEqual(t, inboxEvents(t, db), before)
			_, err := local.GetRecoveryReceipt(owner, claim.ID)
			assertError(t, err, ErrNotFound)
			page, err := local.ListInboxEntries(owner, InboxFilter{}, PageRequest{})
			require(t, err)
			assertEqual(t, len(page.Items), 0)
			if damage == "missing run lookup" || damage == "dangling run lookup" {
				active, err := ledger.ActiveForTask(owner, task.ID)
				require(t, err)
				assertEqual(t, active, claim)
			}
		})
	}
}

func TestExecutionRecoveryReceiptIntegrity(t *testing.T) {
	for _, damage := range []string{"invalid record", "wrong scope", "wrong task", "wrong run identity", "wrong disposition", "missing intent", "missing inbox ID", "missing inbox", "missing receipt", "missing run binding"} {
		t.Run(damage, func(t *testing.T) {
			local, db, ledger, task, claim := runFixture(t)
			owner := task.ProjectID
			run := intendFixtureRun(t, local, claim)
			require(t, local.RecoverInterruptedExecutions(t.Context()))
			receipt := recoveryReceipt(t, local, claim)
			_, err := local.GetRecoveryReceipt("bad", claim.ID)
			assertError(t, err, ErrInvalid)
			_, err = local.GetRecoveryReceipt(owner, "bad")
			assertError(t, err, ErrInvalid)
			_, err = local.GetRecoveryReceipt(projectID(2), claim.ID)
			assertError(t, err, ErrNotFound)

			change := store.Change{Namespace: recoveryNamespace, Key: string(claim.ID)}
			readErr := store.ErrCorrupt
			switch damage {
			case "invalid record":
				change.Value = []byte(`{"observed_at":null}`)
			case "wrong scope", "wrong task", "wrong run identity", "wrong disposition", "missing inbox ID":
				switch damage {
				case "wrong scope":
					receipt.ProjectID = projectID(2)
					readErr = ErrNotFound
				case "wrong task":
					receipt.TaskID = taskID(42)
				case "wrong run identity":
					receipt.RunID = runIDForClaim(ClaimID(taskID(42)))
				case "wrong disposition":
					receipt.Disposition, receipt.InboxID = RecoveryNoLaunch, ""
				case "missing inbox ID":
					receipt.InboxID = ""
				}
				value, err := json.Marshal(receipt)
				require(t, err)
				change.Value = value
			case "missing intent":
				run.Revision, run.State, run.LaunchIntentAt = 1, RunPrepared, time.Time{}
				value, err := json.Marshal(runRecord{Kind: run.State, Run: run})
				require(t, err)
				change = store.Change{Namespace: runNamespace(owner), Key: string(run.ID), Value: value}
			case "missing inbox":
				change = store.Change{Namespace: inboxNamespace(owner), Key: string(receipt.InboxID), Delete: true}
			case "missing receipt":
				change.Delete = true
				readErr = ErrNotFound
			case "missing run binding":
				change = store.Change{Namespace: runBindingNamespace(owner), Key: string(claim.ID), Delete: true}
			}
			recoveryFixtureWrite(t, db, change)
			before := inboxEvents(t, db)
			attempt := runReadOnly(t, db)
			_, err = attempt.GetRecoveryReceipt(owner, claim.ID)
			assertError(t, err, readErr)
			assertError(t, attempt.RecoverInterruptedExecutions(t.Context()), store.ErrCorrupt)
			assertEqual(t, inboxEvents(t, db), before)
			active, err := ledger.ActiveForTask(owner, task.ID)
			require(t, err)
			assertEqual(t, active, claim)
		})
	}
}

func TestExecutionRecoveryFencesCurrentDecisionForBoundRuns(t *testing.T) {
	for _, state := range []RunState{RunPrepared, RunLaunchIntended} {
		for _, race := range []bool{false, true} {
			name := string(state) + "/missing"
			if race {
				name = string(state) + "/removed during publication"
			}
			t.Run(name, func(t *testing.T) {
				local, db, ledger, task, claim := runFixture(t)
				owner := task.ProjectID
				var run Run
				if state == RunPrepared {
					run = bindFixtureRun(t, local, claim)
				} else {
					run = intendFixtureRun(t, local, claim)
				}
				stopped, decision := decide(t, local, task, Stop, PlanVersion{})
				var before []store.Event
				removeDecision := func() {
					recoveryFixtureWrite(t, db, store.Change{Namespace: decisionNamespace(owner, task.ID),
						Key: versionKey(decision.Version), Delete: true})
					before = inboxEvents(t, db)
				}
				attempt, want := local, store.ErrCorrupt
				if race {
					attempt = NewLocal(db, func() time.Time { removeDecision(); return fixtureTime })
					want = ErrConflict
				} else {
					removeDecision()
				}

				assertError(t, attempt.RecoverInterruptedExecutions(t.Context()), want)
				assertEqual(t, inboxEvents(t, db), before)
				_, err := local.GetRecoveryReceipt(owner, claim.ID)
				assertError(t, err, ErrNotFound)
				_, err = local.GetInboxEntry(owner, InboxID(claim.ID))
				assertError(t, err, ErrNotFound)
				active, err := ledger.ActiveForTask(owner, task.ID)
				require(t, err)
				assertEqual(t, active, claim)
				current, err := local.GetTask(owner, task.ID)
				require(t, err)
				assertEqual(t, current, stopped)
				preserved, err := local.GetRun(owner, run.ID)
				require(t, err)
				assertEqual(t, preserved, run)
			})
		}
	}
}

func TestExecutionRecoveryRejectsInjectedInboxArtifact(t *testing.T) {
	local, db, ledger, task, claim := runFixture(t)
	owner := task.ProjectID
	artifacts, err := OpenArtifacts(local, t.TempDir())
	require(t, err)
	artifact := planArtifact(t, artifacts, task)
	intendFixtureRun(t, local, claim)
	require(t, local.RecoverInterruptedExecutions(t.Context()))
	receipt := recoveryReceipt(t, local, claim)
	read, err := local.AcknowledgeInboxEntry(owner, receipt.InboxID, 1, "operator")
	require(t, err)
	resolved, err := local.ResolveInboxEntry(owner, receipt.InboxID, read.Revision, InboxResolutionInput{
		Actor: "operator", Disposition: InboxAcknowledged,
	})
	require(t, err)
	attempt := runReadOnly(t, db)
	require(t, attempt.RecoverInterruptedExecutions(t.Context()))
	assertEqual(t, recoveryReceipt(t, attempt, claim), receipt)

	// Even a valid task artifact cannot be added to the immutable recovery context.
	resolved.Artifacts = []InboxArtifactRef{{ID: artifact.ArtifactID, Version: artifact.Version}}
	value, err := json.Marshal(resolved)
	require(t, err)
	recoveryFixtureWrite(t, db, store.Change{Namespace: inboxNamespace(owner), Key: string(receipt.InboxID), Value: value})
	before := inboxEvents(t, db)
	receiptBytes, err := db.Get(recoveryNamespace, string(claim.ID))
	require(t, err)
	_, err = attempt.GetRecoveryReceipt(owner, claim.ID)
	assertError(t, err, store.ErrCorrupt)
	assertError(t, attempt.RecoverInterruptedExecutions(t.Context()), store.ErrCorrupt)
	active, err := ledger.ActiveForTask(owner, task.ID)
	require(t, err)
	assertEqual(t, active, claim)
	current, err := local.GetInboxEntry(owner, receipt.InboxID)
	require(t, err)
	assertEqual(t, current, resolved)
	stored, err := db.Get(recoveryNamespace, string(claim.ID))
	require(t, err)
	assertEqual(t, stored, receiptBytes)
	assertEqual(t, inboxEvents(t, db), before)
}

func TestExecutionRecoveryFailureDoesNotPublishPartialDisposition(t *testing.T) {
	t.Run("empty and canceled", func(t *testing.T) {
		_, db := backendFixture(t)
		attempt := runReadOnly(t, db)
		require(t, attempt.RecoverInterruptedExecutions(t.Context()))
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		assertError(t, attempt.RecoverInterruptedExecutions(ctx), context.Canceled)
		assertEqual(t, len(inboxEvents(t, db)), 0)
	})
	for _, failure := range []string{"zero clock", "unserializable clock", "cancellation", "closed database"} {
		t.Run(failure, func(t *testing.T) {
			local, db, ledger, task, claim := runFixture(t)
			intendFixtureRun(t, local, claim)
			before := inboxEvents(t, db)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			want := ErrInvalid
			switch failure {
			case "cancellation":
				want = context.Canceled
			case "closed database":
				want = store.ErrClosed
			}
			attempt := NewLocal(db, func() time.Time {
				switch failure {
				case "zero clock":
					return time.Time{}
				case "unserializable clock":
					return time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC)
				case "cancellation":
					cancel()
				case "closed database":
					require(t, db.Close())
				}
				return fixtureTime
			})
			assertError(t, attempt.RecoverInterruptedExecutions(ctx), want)
			if failure == "closed database" {
				return
			}
			assertEqual(t, inboxEvents(t, db), before)
			active, err := ledger.ActiveForTask(task.ProjectID, task.ID)
			require(t, err)
			assertEqual(t, active, claim)
			_, err = local.GetRecoveryReceipt(task.ProjectID, claim.ID)
			assertError(t, err, ErrNotFound)
			page, err := local.ListInboxEntries(task.ProjectID, InboxFilter{}, PageRequest{})
			require(t, err)
			assertEqual(t, len(page.Items), 0)
		})
	}
}

type recoveryBoundaryContext struct {
	context.Context
	checks int
	before map[int]func()
}

func (ctx *recoveryBoundaryContext) Err() error {
	ctx.checks++
	if interleave := ctx.before[ctx.checks]; interleave != nil {
		interleave()
	}
	return ctx.Context.Err()
}

func TestExecutionRecoveryRechecksPagedObservations(t *testing.T) {
	for _, step := range []struct {
		name string
		at   int
		want error
	}{
		{"cancel after ledger validation", 2, context.Canceled},
		{"cancel after page read", 3, context.Canceled},
		{"damage the head after ledger validation", 2, store.ErrCorrupt},
		{"release after page read", 3, ErrConflict},
		{"malformed claim index after ledger validation", 2, store.ErrCorrupt},
		{"wrong task index after ledger validation", 2, store.ErrCorrupt},
	} {
		t.Run(step.name, func(t *testing.T) {
			local, db, ledger, task, claim := runFixture(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			before := inboxEvents(t, db)
			interleave := func() {
				switch step.name {
				case "cancel after ledger validation", "cancel after page read":
					cancel()
				case "damage the head after ledger validation":
					recoveryFixtureWrite(t, db, store.Change{Namespace: reservationHeadNamespace, Key: reservationHeadKey, Value: []byte("{}")})
				case "release after page read":
					_, err := ledger.Release(task.ProjectID, claim.ID, claim.Revision, "concurrent operator")
					require(t, err)
				case "malformed claim index after ledger validation":
					recoveryFixtureWrite(t, db, store.Change{Namespace: reservationActiveNamespace,
						Key: reservationActiveKey(task.ProjectID, task.ID), Value: []byte("unknown")})
				case "wrong task index after ledger validation":
					recoveryFixtureWrite(t, db, store.Change{Namespace: reservationActiveNamespace,
						Key: reservationActiveKey(task.ProjectID, taskID(0)), Value: []byte(claim.ID)})
				}
				before = inboxEvents(t, db)
			}
			boundary := &recoveryBoundaryContext{Context: ctx, before: map[int]func(){step.at: interleave}}
			assertError(t, runReadOnly(t, db).RecoverInterruptedExecutions(boundary), step.want)
			assertEqual(t, inboxEvents(t, db), before)
			_, err := local.GetRecoveryReceipt(task.ProjectID, claim.ID)
			assertError(t, err, ErrNotFound)
		})
	}
}
