package tracking

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/harness"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
)

const nativeFixtureID = "0199a213-81c0-7800-8aa1-bbab2a035a53"

func finishNativeBatchFixture(t *testing.T, local *Local, claim Reservation) NativeTarget {
	t.Helper()
	run := bindFixtureRun(t, local, claim)
	spec := resourceFixtureSpec()
	spec.Shared = nil
	bundle, err := local.BeginRunResources(run.ProjectID, run.ID, spec)
	require(t, err)
	bundle, err = local.AdvanceRunResources(run.ProjectID, run.ID, bundle.Revision, ResourcesReady, resourceFixtureProof())
	require(t, err)
	_, grant, err := local.RecordHarnessLaunch(run.ProjectID, run.ID, run.Revision, bundle.Revision, "codex", nil)
	require(t, err)
	code := 0
	_, err = local.FinishHarnessExecution(grant, HarnessCompletion{
		Outcome: HarnessSucceeded, ExitCode: &code, Observations: []harness.EventKind{harness.EventResult},
		Stdout: HarnessOutput{Unavailable: true}, Stderr: HarnessOutput{Unavailable: true},
		Result: &harness.Result{Status: harness.ResultSuccess, Continuation: harness.Continuation{SessionID: nativeFixtureID}},
	})
	require(t, err)
	target, _, err := local.FindNativeTarget(run.ProjectID, run.TaskID, run.ID)
	require(t, err)
	return target
}

func TestNativeBindingFaultsAndMutationFences(t *testing.T) {
	l, db, ledger, task, claim := runFixture(t)
	target := finishNativeBatchFixture(t, l, claim)
	before := inboxEvents(t, db)
	_, err := l.RecordNativeLaunch(NativeTarget{}, "")
	assertError(t, err, ErrInvalid)
	_, err = l.RecordNativeLaunch(target, "different")
	assertError(t, err, ErrInvalid)
	_, err = l.FinishNativeSession(NativeLaunch{}, NativeStartFailed, nil)
	assertError(t, err, ErrInvalid)
	_, err = l.GetNativeStatus(projectID(9), task.ID)
	assertError(t, err, ErrNotFound)
	_, _, err = l.FindNativeTarget("bad project", task.ID, "")
	assertError(t, err, ErrInvalid)
	wrong := target
	wrong.SessionID = strings.Repeat("f", 8) + nativeFixtureID[8:]
	_, err = l.RecordNativeLaunch(wrong, target.RunID)
	assertError(t, err, ErrConflict)

	clock := NewLocal(db, func() time.Time { return time.Time{} })
	_, err = clock.RecordNativeLaunch(target, target.RunID)
	assertError(t, err, ErrInvalid)
	assertEqual(t, inboxEvents(t, db), before)

	// A second confirmed batch completion changes the implicit selection
	// between the snapshot and grant commit. No first attempt is recorded.
	secondClaim := takeReservation(t, ledger, task)
	newer := NewLocal(db, func() time.Time {
		finishNativeBatchFixture(t, l, secondClaim)
		return fixtureTime
	})
	_, err = newer.RecordNativeLaunch(target, "")
	assertError(t, err, ErrConflict)
	_, _, err = l.FindNativeTarget(task.ProjectID, task.ID, "")
	assertError(t, err, ErrNativeAmbiguous)
	status, err := l.GetNativeStatus(task.ProjectID, task.ID)
	require(t, err)
	assertEqual(t, status.Last, nil)

	future := fixtureTime.Add(time.Hour)
	grant, err := NewLocal(db, func() time.Time { return future }).RecordNativeLaunch(target, target.RunID)
	require(t, err)
	_, err = clock.FinishNativeSession(grant, NativeUncertain, nil)
	assertError(t, err, ErrInvalid)
	_, err = l.FinishNativeSession(grant, "unknown status", nil)
	assertError(t, err, ErrInvalid)
	finished, err := l.FinishNativeSession(grant, NativeStartFailed, nil)
	require(t, err)
	assertEqual(t, finished.FinishedAt, future)
	if !finished.Valid() {
		t.Fatal("time regression damaged recorded process outcome")
	}

	reopened, err := l.RecordNativeLaunch(target, target.RunID)
	require(t, err)
	assertEqual(t, reopened.session.IntendedAt, future)
	if reopened.session.AttemptID == finished.AttemptID {
		t.Fatal("second intent reused a stale attempt")
	}
	_, err = l.FinishNativeSession(grant, NativeExited, nil)
	assertError(t, err, ErrInvalid)
}

func TestNativeStatusAutopilotRetirementRejectsCorruptRunProof(t *testing.T) {
	local, db, view, owner := triggerFixture(t, `,"retries":0`)
	task, err := local.CreateFlowTask(view, NewTask{Title: "Keep valid native continuations"})
	require(t, err)
	firstClaim, _, err := local.TriggerAutopilot(view, "intake", task.ID, task.Revision, "operator")
	require(t, err)
	first := finishNativeBatchFixture(t, local, firstClaim)
	task, err = local.GetTask(owner, task.ID)
	require(t, err)
	receipt, err := local.UpdateCard(view, task.ID, task.Revision, CardUpdate{Phase: task.Phase, Status: StatusQueued, Actor: "operator"}, false)
	require(t, err)
	secondClaim, _, err := local.TriggerAutopilot(view, "intake", task.ID, receipt.Task.Revision, "operator")
	require(t, err)
	second := finishNativeBatchFixture(t, local, secondClaim)

	// Both the new completion and each proposed predecessor must have
	// intact canonical ownership records before a retirement can proceed.
	overwriteHistory(t, db, runNamespace(owner), string(first.RunID), []byte("{}"))
	for _, id := range []RunID{first.RunID, second.RunID} {
		_, _, err := local.SupersededAutopilotWorkspaces(owner, task.ID, id)
		assertError(t, err, store.ErrCorrupt)
	}
}

func TestNativeStoredOwnershipCorruptionPreservesWorktree(t *testing.T) {
	for _, kind := range []string{"missing task row", "bad task row", "bad lease", "wrong generation", "missing lease", "wrong run", "bad batch", "bad run", "bad reservation head"} {
		t.Run(kind, func(t *testing.T) {
			l, db, ledger, task, claim := runFixture(t)
			target := finishNativeBatchFixture(t, l, claim)
			taskKey := reservationActiveKey(task.ProjectID, task.ID)
			if kind == "bad batch" || kind == "bad run" || kind == "bad reservation head" {
				switch kind {
				case "bad batch":
					overwriteHistory(t, db, harnessNamespace(task.ProjectID), string(target.RunID), []byte("{}"))
				case "bad run":
					overwriteHistory(t, db, runNamespace(task.ProjectID), string(target.RunID), []byte("{}"))
				case "bad reservation head":
					overwriteHistory(t, db, reservationHeadNamespace, reservationHeadKey, []byte("{}"))
				}
				_, _, err := l.FindNativeTarget(task.ProjectID, task.ID, "")
				assertError(t, err, store.ErrCorrupt)
				_, err = l.GetNativeStatus(task.ProjectID, task.ID)
				assertError(t, err, store.ErrCorrupt)
				return
			}
			grant, err := l.RecordNativeLaunch(target, target.RunID)
			require(t, err)
			// A second task binding to the same UUID must fail closed if the
			// active global ownership cannot be reconstructed.
			other := createTask(t, l, task.ProjectID)
			competitor := finishNativeBatchFixture(t, l, takeReservation(t, ledger, other))
			before := inboxEvents(t, db)
			switch kind {
			case "missing task row":
				require(t, db.Write([]store.Change{{Namespace: nativeAudit, Key: taskKey, Delete: true}}, []store.NewEvent{{Namespace: "fixture"}}))
			case "bad task row":
				overwriteHistory(t, db, nativeAudit, taskKey, []byte("{}"))
			case "bad lease":
				overwriteHistory(t, db, nativeLeases, target.key(), []byte("invalid"))
			case "wrong generation":
				overwriteHistory(t, db, nativeLeases, target.key(), []byte(taskKey+":"+strings.Repeat("f", 32)))
			case "missing lease":
				require(t, db.Write([]store.Change{{Namespace: nativeLeases, Key: target.key(), Delete: true}}, []store.NewEvent{{Namespace: "fixture"}}))
			case "wrong run":
				corrupt := grant.session
				corrupt.RunID = competitor.RunID
				raw, err := json.Marshal(corrupt)
				require(t, err)
				overwriteHistory(t, db, nativeAudit, taskKey, raw)
				_, err = l.GetNativeStatus(task.ProjectID, task.ID)
				assertError(t, err, store.ErrCorrupt)
			}
			err = l.CheckRunResourceRemoval(task.ProjectID, target.RunID)
			assertError(t, err, store.ErrCorrupt)
			_, err = l.FinishNativeSession(grant, NativeStartFailed, nil)
			if kind == "missing task row" {
				assertError(t, err, ErrConflict)
			} else {
				assertError(t, err, store.ErrCorrupt)
			}
			_, err = l.RecordNativeLaunch(competitor, competitor.RunID)
			assertError(t, err, store.ErrCorrupt)
			assertEqual(t, len(inboxEvents(t, db)), len(before)+1)
		})
	}
}

func TestNativeMissingLeaseChecksLaterHistoryPages(t *testing.T) {
	l, db, ledger, task, claim := runFixture(t)
	target := finishNativeBatchFixture(t, l, claim)
	other := createTask(t, l, task.ProjectID)
	competitor := finishNativeBatchFixture(t, l, takeReservation(t, ledger, other))
	grant, err := l.RecordNativeLaunch(target, target.RunID)
	require(t, err)
	_, err = l.RecordNativeLaunch(competitor, competitor.RunID)
	assertError(t, err, ErrNativeBusy)

	// Released attempts for this adapter/session can precede the orphaned
	// held attempt. Cross the page boundary to reach the matching hold.
	var changes []store.Change
	for i := 1; i <= MaxPageSize; i++ {
		historical := grant.session
		historical.ProjectID = projectID(0)
		historical.TaskID = taskID(i)
		historical.State = NativeStartFailed
		historical.FinishedAt = historical.IntendedAt
		raw, err := json.Marshal(historical)
		require(t, err)
		changes = append(changes, store.Change{
			Namespace: nativeAudit, Key: reservationActiveKey(historical.ProjectID, historical.TaskID), Value: raw,
		})
	}
	changes = append(changes, store.Change{Namespace: nativeLeases, Key: target.key(), Delete: true})
	require(t, db.Write(changes, []store.NewEvent{{Namespace: "fixture"}}))
	_, err = l.RecordNativeLaunch(competitor, competitor.RunID)
	assertError(t, err, store.ErrCorrupt)
	status, err := l.GetNativeStatus(competitor.ProjectID, competitor.TaskID)
	require(t, err)
	assertEqual(t, status.Last, nil)

	// With intact paired records, the exact owner can finish and another
	// task can acquire the same canonical session after the hold ends.
	lease := reservationActiveKey(target.ProjectID, target.TaskID) + ":" + grant.session.AttemptID
	overwriteHistory(t, db, nativeLeases, target.key(), []byte(lease))
	_, err = l.FinishNativeSession(grant, NativeStartFailed, nil)
	require(t, err)
	_, err = l.RecordNativeLaunch(competitor, competitor.RunID)
	require(t, err)
}

func TestNativeStatusCandidateProvenance(t *testing.T) {
	l, db, _, task, claim := runFixture(t)
	start := fixtureTime.Add(time.Hour)
	run := bindFixtureRun(t, l, claim)
	target := finishNativeBatchFixture(t, NewLocal(db, func() time.Time { return start }), claim)

	status, err := l.GetNativeStatus(task.ProjectID, task.ID)
	require(t, err)
	raw, err := json.Marshal(status)
	require(t, err)
	var wire struct {
		Details map[RunID]struct {
			Adapter string    `json:"adapter"`
			Phase   Phase     `json:"phase"`
			Start   time.Time `json:"started_at"`
		} `json:"candidate_details"`
	}
	require(t, json.Unmarshal(raw, &wire))
	assertEqual(t, status.Candidates, []RunID{target.RunID})
	assertEqual(t, len(wire.Details), 1)
	details := wire.Details[target.RunID]
	assertEqual(t, details.Adapter, "codex")
	assertEqual(t, details.Phase, run.Phase)
	assertEqual(t, details.Start, start)
}

func TestNativeStatusBoundedCandidatesAndAudit(t *testing.T) {
	l, db, ledger, task, claim := runFixture(t)
	first := finishNativeBatchFixture(t, l, claim)
	for range MaxNativeCandidates {
		finishNativeBatchFixture(t, l, takeReservation(t, ledger, task))
	}
	for range MaxNativeCandidates {
		other := createTask(t, l, task.ProjectID)
		finishNativeBatchFixture(t, l, takeReservation(t, ledger, other))
	}
	status, err := l.GetNativeStatus(task.ProjectID, task.ID)
	require(t, err)
	if !status.Valid() || !status.MoreCandidates || len(status.Candidates) != MaxNativeCandidates ||
		len(status.CandidateDetails) != len(status.Candidates) {
		t.Fatalf("status did not bound candidates: %+v", status)
	}
	// A task without a run needs to search past a full page of other tasks'
	// executions before concluding that there is no verified continuation.
	unstarted := createTask(t, l, task.ProjectID)
	empty, err := l.GetNativeStatus(unstarted.ProjectID, unstarted.ID)
	require(t, err)
	if !empty.Valid() || len(empty.Candidates) != 0 || len(empty.CandidateDetails) != 0 || empty.Last != nil {
		t.Fatalf("task without a managed run returned %+v", empty)
	}
	before := inboxEvents(t, db)
	grant, err := l.RecordNativeLaunch(first, first.RunID)
	require(t, err)
	finished, err := l.FinishNativeSession(grant, NativeUncertain, nil)
	require(t, err)
	events := inboxEvents(t, db)[len(before):]
	assertEqual(t, len(events), 2)
	for i, want := range []NativeSession{grant.session, finished} {
		var recorded NativeSession
		require(t, json.Unmarshal(events[i].Data, &recorded))
		assertEqual(t, events[i].Namespace, nativeAudit)
		assertEqual(t, recorded, want)
	}
}

func TestNativeValidationRejectsImpossibleReceipts(t *testing.T) {
	l, db, _, task, claim := runFixture(t)
	target := finishNativeBatchFixture(t, l, claim)
	grant, err := l.RecordNativeLaunch(target, target.RunID)
	require(t, err)
	code := 0
	for _, session := range []NativeSession{
		{}, {NativeTarget: target, State: NativeLaunchIntended, IntendedAt: fixtureTime},
		{NativeTarget: target, AttemptID: grant.session.AttemptID, State: NativeLaunchIntended, IntendedAt: fixtureTime, ExitCode: &code},
		{NativeTarget: target, AttemptID: grant.session.AttemptID, State: NativeExited, IntendedAt: fixtureTime},
	} {
		if session.Valid() {
			t.Fatalf("invalid receipt accepted: %+v", session)
		}
	}
	for _, status := range []NativeStatus{
		{}, {ProjectID: task.ProjectID, TaskID: task.ID, Candidates: []RunID{}, MoreCandidates: true},
		{ProjectID: task.ProjectID, TaskID: task.ID, Candidates: []RunID{"bad"}},
		{ProjectID: task.ProjectID, TaskID: task.ID, Candidates: []RunID{target.RunID, target.RunID}},
	} {
		if status.Valid() {
			t.Fatalf("invalid status accepted: %+v", status)
		}
	}
	invalidTime := grant.session
	invalidTime.IntendedAt = time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := l.publishNativeSession(nil, invalidTime); err == nil {
		t.Fatal("unserializable intent was recorded")
	}
	// The trusted completion writer must not release the hold if it loses
	// the compare-and-swap after reading process ownership.
	other, _, err := read(db, nativeAudit, reservationActiveKey(task.ProjectID, task.ID), func(_, _ string, raw []byte) ([]byte, error) { return raw, nil })
	require(t, err)
	clock := NewLocal(db, func() time.Time {
		copy := grant.session
		copy.IntendedAt = fixtureTime.Add(time.Minute)
		raw, err := json.Marshal(copy)
		require(t, err)
		overwriteHistory(t, db, nativeAudit, reservationActiveKey(task.ProjectID, task.ID), raw)
		return fixtureTime
	})
	_, err = clock.FinishNativeSession(grant, NativeStartFailed, nil)
	assertError(t, err, ErrConflict)
	overwriteHistory(t, db, nativeAudit, reservationActiveKey(task.ProjectID, task.ID), other)
	require(t, db.Close())
	_, err = l.GetNativeStatus(task.ProjectID, task.ID)
	assertError(t, err, store.ErrClosed)
	assertError(t, checkNativeLeaseAbsent(db, target.key()), store.ErrClosed)
}

func TestNativeSelectionIgnoresReleasedCandidateAndRejectsDamagedEvidence(t *testing.T) {
	l, db, _, task, claim := runFixture(t)
	target := finishNativeBatchFixture(t, l, claim)
	_, err := l.AdvanceRunResources(target.ProjectID, target.RunID, target.ResourceRevision, ResourcesRemoving, resourceFixtureProof())
	require(t, err)
	status, err := l.GetNativeStatus(task.ProjectID, task.ID)
	require(t, err)
	if len(status.Candidates) != 0 {
		t.Fatal("workspace in removal is listed as resumable")
	}
	_, err = l.RecordNativeLaunch(target, target.RunID)
	assertError(t, err, ErrNativeWorkspace)

	// Keep the harness row readable so the validator must detect that its
	// continuation points to a damaged exact worktree journal.
	overwriteHistory(t, db, resourceNamespace(task.ProjectID), string(target.RunID), []byte("{}"))
	_, _, err = l.FindNativeTarget(task.ProjectID, task.ID, target.RunID)
	assertError(t, err, store.ErrCorrupt)
	_, err = l.GetNativeStatus(task.ProjectID, task.ID)
	assertError(t, err, store.ErrCorrupt)

	err = db.ReadRecords(func(view store.RecordView) error {
		return eachNativeAttempt(view, project.ID(strings.Repeat("x", 1<<16)), task.ID, nil)
	})
	assertError(t, err, store.ErrInvalid)

	key := reservationActiveKey(task.ProjectID, task.ID)
	overwriteHistory(t, db, nativeAudit, key, []byte("{}"))
	_, _, err = l.FindNativeTarget(task.ProjectID, task.ID, target.RunID)
	assertError(t, err, store.ErrCorrupt)
	_, err = l.GetNativeStatus(task.ProjectID, task.ID)
	assertError(t, err, store.ErrCorrupt)
}

func TestReviewedNativeLaunchFencesTaskAndPriorAttempt(t *testing.T) {
	local, _, _, task, claim := runFixture(t)
	target := finishNativeBatchFixture(t, local, claim)
	current, err := local.GetTask(task.ProjectID, task.ID)
	require(t, err)
	stale := &NativeOpenReview{TaskRevision: current.Revision + 1}
	_, _, err = local.FindReviewedNativeTarget(task.ProjectID, task.ID, target.RunID, stale)
	assertError(t, err, ErrConflict)
	_, err = local.RecordReviewedNativeLaunch(target, target.RunID, stale)
	assertError(t, err, ErrConflict)

	review := &NativeOpenReview{TaskRevision: current.Revision}
	grant, err := local.RecordReviewedNativeLaunch(target, target.RunID, review)
	require(t, err)
	code := 0
	ended, err := local.FinishNativeSession(grant, NativeExited, &code)
	require(t, err)
	_, err = local.RecordReviewedNativeLaunch(target, target.RunID, review)
	assertError(t, err, ErrConflict)
	review.LastAttempt = ended.AttemptID
	next, err := local.RecordReviewedNativeLaunch(target, target.RunID, review)
	require(t, err)
	if next.session.AttemptID == ended.AttemptID || next.session.NativeTarget != ended.NativeTarget {
		t.Fatalf("fresh review did not reserve a separate attempt for the exact run: %+v", next.session)
	}
	_, err = local.FinishNativeSession(next, NativeExited, &code)
	require(t, err)
}

func TestNativeContinuationUsesArchivedHarnessReceipt(t *testing.T) {
	local, db := backendFixture(t)
	spec := resourceFixtureSpec()
	digest := sha256.Sum256([]byte(spec.CommonDir))
	owner := project.ID(hex.EncodeToString(digest[:]))
	enableReservations(t, local, owner)
	task := createTask(t, local, owner)
	ledger := local.Reservations(reservationSettings(t, ""))
	target := finishNativeBatchFixture(t, local, takeReservation(t, ledger, task))
	run, err := local.GetRun(owner, target.RunID)
	require(t, err)

	// The old worker could stop after the exact harness receipt and before
	// writing its inferred handoff. Preserve that durable snapshot.
	run.Investigation = true
	legacy := Investigation{ProjectID: owner, RunID: run.ID,
		InvestigationSpec: InvestigationSpec{
			CommonDir: spec.CommonDir, Commit: spec.Commit,
			Route: config.Route{Harness: config.Codex},
		}}
	runRaw, err := json.Marshal(runRecord{Kind: run.State, Run: run})
	require(t, err)
	legacyRaw, err := json.Marshal(legacy)
	require(t, err)
	require(t, db.Write([]store.Change{
		{Namespace: runNamespace(owner), Key: string(run.ID), Value: runRaw},
		{Namespace: investigationNamespace, Key: string(run.ID), Value: legacyRaw},
	}, []store.NewEvent{{Namespace: "fixture"}}))

	resumed, resources, err := local.FindNativeTarget(owner, task.ID, run.ID)
	require(t, err)
	assertEqual(t, resumed, target)
	assertEqual(t, resources.RunID, run.ID)
	session, err := local.RecordNativeLaunch(resumed, run.ID)
	require(t, err)
	assertError(t, local.CheckRunResourceRemoval(owner, run.ID), ErrNativeBusy)
	_, err = local.FinishNativeSession(session, NativeStartFailed, nil)
	require(t, err)
	removed, err := local.AdvanceRunResources(owner, run.ID, resources.Revision, ResourcesRemoving, resources.Worktree)
	require(t, err)
	_, err = local.AdvanceRunResources(owner, run.ID, removed.Revision, ResourcesReleased, removed.Worktree)
	require(t, err)
	stored, err := local.GetRunResources(owner, run.ID)
	require(t, err)
	assertEqual(t, stored.State, ResourcesReleased)
	_, _, err = local.FindNativeTarget(owner, task.ID, run.ID)
	assertError(t, err, ErrNativeWorkspace)
	got, err := db.Get(investigationNamespace, string(run.ID))
	require(t, err)
	assertEqual(t, got, legacyRaw)
}

func TestNativeSelectionFencesActiveRunDespiteOlderContinuation(t *testing.T) {
	local, db, ledger, task, claim := runFixture(t)
	target := finishNativeBatchFixture(t, local, claim)
	another := bindFixtureRun(t, local, takeReservation(t, ledger, task))
	_, granted, err := local.RecordLaunchIntent(task.ProjectID, another.ID, another.Revision, nil)
	require(t, err)
	assertEqual(t, granted, true)
	_, _, err = local.FindNativeTarget(task.ProjectID, task.ID, target.RunID)
	assertError(t, err, ErrNativeBusy)
	overwriteHistory(t, db, runBindingNamespace(task.ProjectID), string(another.ClaimID), []byte("broken"))
	_, _, err = local.FindNativeTarget(task.ProjectID, task.ID, target.RunID)
	assertError(t, err, store.ErrCorrupt)
}

func TestTask60NativeStatusKeepsNewestCandidates(t *testing.T) {
	l, _, ledger, task, claim := runFixture(t)
	var targets []NativeTarget
	for i := range MaxNativeCandidates + 1 {
		if i > 0 {
			claim = takeReservation(t, ledger, task)
		}
		targets = append(targets, finishNativeBatchFixture(t, l, claim))
	}
	slices.SortFunc(targets, func(a, b NativeTarget) int { return strings.Compare(string(a.RunID), string(b.RunID)) })
	// Give the last ID the latest valid start while the rest have equal times.
	newest := targets[len(targets)-1]
	row, err := readHarnessRow(l.db, task.ProjectID, newest.RunID)
	require(t, err)
	run, _, err := readRun(l.db, task.ProjectID, newest.RunID)
	require(t, err)
	row.IntendedAt = row.IntendedAt.Add(time.Second)
	row.FinishedAt = row.IntendedAt
	run.LaunchIntentAt = row.IntendedAt
	batch, err := json.Marshal(row)
	require(t, err)
	runBytes, err := json.Marshal(runRecord{Kind: run.State, Run: run})
	require(t, err)
	overwriteHistory(t, l.db, harnessNamespace(task.ProjectID), string(newest.RunID), batch)
	overwriteHistory(t, l.db, runNamespace(task.ProjectID), string(newest.RunID), runBytes)
	status, err := l.GetNativeStatus(task.ProjectID, task.ID)
	require(t, err)
	if !status.Valid() || !status.MoreCandidates || !slices.Contains(status.Candidates, newest.RunID) {
		t.Fatalf("candidate window excluded the newest run %s: %v", newest.RunID, status.Candidates)
	}
}

func releaseNativeFixture(t *testing.T, local *Local, target NativeTarget) {
	t.Helper()
	bundle, err := local.AdvanceRunResources(target.ProjectID, target.RunID, target.ResourceRevision, ResourcesRemoving, resourceFixtureProof())
	require(t, err)
	_, err = local.AdvanceRunResources(target.ProjectID, target.RunID, bundle.Revision, ResourcesReleased, resourceFixtureProof())
	require(t, err)
}

func TestNativeStatusListsReleasedRunsWithoutOfferingThem(t *testing.T) {
	l, db, ledger, task, claim := runFixture(t)
	start := fixtureTime.Add(time.Hour)
	released := finishNativeBatchFixture(t, NewLocal(db, func() time.Time { return start }), claim)
	releaseNativeFixture(t, l, released)
	ready := finishNativeBatchFixture(t, NewLocal(db, func() time.Time { return start.Add(time.Hour) }), takeReservation(t, ledger, task))

	// A released run that recorded no harness session has nothing to list.
	silent := bindFixtureRun(t, l, takeReservation(t, ledger, task))
	spec := resourceFixtureSpec()
	spec.Shared = nil
	bundle, err := l.BeginRunResources(silent.ProjectID, silent.ID, spec)
	require(t, err)
	bundle, err = l.AdvanceRunResources(silent.ProjectID, silent.ID, bundle.Revision, ResourcesReady, resourceFixtureProof())
	require(t, err)
	_, grant, err := l.RecordHarnessLaunch(silent.ProjectID, silent.ID, silent.Revision, bundle.Revision, "codex", nil)
	require(t, err)
	code := 0
	_, err = l.FinishHarnessExecution(grant, HarnessCompletion{
		Outcome: HarnessSucceeded, ExitCode: &code, Observations: []harness.EventKind{harness.EventResult},
		Stdout: HarnessOutput{Unavailable: true}, Stderr: HarnessOutput{Unavailable: true},
		Result: &harness.Result{Status: harness.ResultSuccess},
	})
	require(t, err)
	releaseNativeFixture(t, l, NativeTarget{ProjectID: silent.ProjectID, RunID: silent.ID, ResourceRevision: bundle.Revision})

	status, err := l.GetNativeStatus(task.ProjectID, task.ID)
	require(t, err)
	if !status.Valid() {
		t.Fatalf("status with a released run is invalid: %+v", status)
	}
	assertEqual(t, status.Candidates, []RunID{ready.RunID})
	assertEqual(t, status.Released, []RunID{released.RunID})
	assertEqual(t, status.MoreReleased, false)
	details := status.CandidateDetails[released.RunID]
	assertEqual(t, details.Adapter, "codex")
	assertEqual(t, details.StartedAt, start)
	if details.Phase == "" {
		t.Fatal("released run lost its recorded phase")
	}
	assertEqual(t, status.RunsByStart(), []RunID{ready.RunID, released.RunID})

	// History is display only: the released run stays unselectable and
	// does not make the implicit selection ambiguous.
	_, _, err = l.FindNativeTarget(task.ProjectID, task.ID, released.RunID)
	assertError(t, err, ErrNativeWorkspace)
	selected, _, err := l.FindNativeTarget(task.ProjectID, task.ID, "")
	require(t, err)
	assertEqual(t, selected, ready)

	raw, err := json.Marshal(status)
	require(t, err)
	var wire struct {
		Released []RunID `json:"released_runs"`
	}
	require(t, json.Unmarshal(raw, &wire))
	assertEqual(t, wire.Released, []RunID{released.RunID})
}

func TestNativeStatusBoundsReleasedRunsToNewest(t *testing.T) {
	l, db, ledger, task, claim := runFixture(t)
	oldest := finishNativeBatchFixture(t, l, claim)
	releaseNativeFixture(t, l, oldest)
	later := NewLocal(db, func() time.Time { return fixtureTime.Add(time.Hour) })
	for range MaxNativeCandidates {
		target := finishNativeBatchFixture(t, later, takeReservation(t, ledger, task))
		releaseNativeFixture(t, l, target)
	}
	status, err := l.GetNativeStatus(task.ProjectID, task.ID)
	require(t, err)
	if !status.Valid() || !status.MoreReleased || status.MoreCandidates || len(status.Candidates) != 0 ||
		len(status.Released) != MaxNativeCandidates || len(status.CandidateDetails) != MaxNativeCandidates ||
		slices.Contains(status.Released, oldest.RunID) || !slices.IsSorted(status.Released) {
		t.Fatalf("released history was not bounded to the newest runs: %+v", status)
	}
}

func TestNativeStatusRejectsImpossibleReleasedRuns(t *testing.T) {
	task := TaskID(strings.Repeat("a", 32))
	first, second := RunID("run_"+strings.Repeat("1", 32)), RunID("run_"+strings.Repeat("2", 32))
	base := func() NativeStatus {
		return NativeStatus{ProjectID: projectID(1), TaskID: task, Candidates: []RunID{}}
	}
	valid := base()
	valid.Candidates, valid.Released = []RunID{second}, []RunID{first}
	valid.CandidateDetails = map[RunID]NativeCandidateDetails{first: {Adapter: "codex"}, second: {Adapter: "codex"}}
	if !valid.Valid() {
		t.Fatalf("valid released history rejected: %+v", valid)
	}
	full := base()
	for i := range MaxNativeCandidates + 1 {
		full.Released = append(full.Released, RunID("run_"+hex.EncodeToString(sha256.New().Sum([]byte{byte(i)}))[:32]))
	}
	slices.Sort(full.Released)
	for name, change := range map[string]func(*NativeStatus){
		"bad id":                  func(s *NativeStatus) { s.Released = []RunID{"bad"} },
		"duplicate":               func(s *NativeStatus) { s.Released = []RunID{first, first} },
		"unsorted":                func(s *NativeStatus) { s.Released = []RunID{second, first} },
		"also selectable":         func(s *NativeStatus) { s.Candidates, s.Released = []RunID{first}, []RunID{first} },
		"more without full":       func(s *NativeStatus) { s.Released, s.MoreReleased = []RunID{first}, true },
		"over the bound":          func(s *NativeStatus) { s.Released = full.Released },
		"history without details": func(s *NativeStatus) { s.History = []RunID{first} },
		"history without state": func(s *NativeStatus) {
			s.History = []RunID{first}
			s.CandidateDetails = map[RunID]NativeCandidateDetails{first: {State: "unknown"}}
		},
		"selectable history": func(s *NativeStatus) {
			s.Candidates, s.History = []RunID{first}, []RunID{first}
			s.CandidateDetails = map[RunID]NativeCandidateDetails{first: {State: DaemonRunRunning}}
		},
		"running candidate": func(s *NativeStatus) {
			s.Candidates = []RunID{first}
			s.CandidateDetails = map[RunID]NativeCandidateDetails{first: {State: DaemonRunRunning}}
		},
		"short history with more": func(s *NativeStatus) { s.History, s.MoreHistory = []RunID{first}, true },
		"unlisted details": func(s *NativeStatus) {
			s.Released = []RunID{first}
			s.CandidateDetails = map[RunID]NativeCandidateDetails{second: {}}
		},
	} {
		status := base()
		change(&status)
		if status.Valid() {
			t.Fatalf("%s accepted: %+v", name, status)
		}
	}
}
