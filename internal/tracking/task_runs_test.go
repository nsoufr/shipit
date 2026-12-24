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

const runFixtureConversation = "0199a213-81c0-7800-8aa1-bbab2a035a53"

// endedRun is a run that ended with a conversation and a ready workspace.
type endedRun struct {
	ProjectID        project.ID
	TaskID           TaskID
	RunID            RunID
	ResourceRevision uint64
}

func finishRunFixture(t *testing.T, local *Local, claim Reservation) endedRun {
	t.Helper()
	return finishRunAs(t, local, claim, runFixtureConversation)
}

// finishRunAs ends a run of claim with the conversation it had.
func finishRunAs(t *testing.T, local *Local, claim Reservation, conversation string) endedRun {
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
		Result: &harness.Result{Status: harness.ResultSuccess, Continuation: harness.Continuation{SessionID: conversation}},
	})
	require(t, err)
	found := findRun(t, local, run.ProjectID, run.TaskID, run.ID)
	assertEqual(t, found.Harness, "codex")
	assertEqual(t, found.ID, conversation)
	return endedRun{run.ProjectID, run.TaskID, run.ID, found.Workspace.Revision}
}

func findRunAt(t *testing.T, local *Local, owner project.ID, task TaskID, run RunID) (RunConversation, error) {
	t.Helper()
	current, err := local.GetTask(owner, task)
	require(t, err)
	return local.FindRunConversation(owner, task, run, current.Revision)
}

func findRun(t *testing.T, local *Local, owner project.ID, task TaskID, run RunID) RunConversation {
	t.Helper()
	found, err := findRunAt(t, local, owner, task, run)
	require(t, err)
	return found
}

func TestTaskRunsAutopilotRetirementRejectsCorruptRunProof(t *testing.T) {
	local, db, view, owner := triggerFixture(t, `,"retries":0`)
	task, err := local.CreateFlowTask(view, NewTask{Title: "Keep valid native continuations"})
	require(t, err)
	firstClaim, _, err := local.TriggerAutopilot(view, "intake", task.ID, task.Revision, "operator")
	require(t, err)
	first := finishRunFixture(t, local, firstClaim)
	task, err = local.GetTask(owner, task.ID)
	require(t, err)
	receipt, err := local.UpdateCard(view, task.ID, task.Revision, CardUpdate{Phase: task.Phase, Status: StatusQueued, Actor: "operator"}, false)
	require(t, err)
	secondClaim, _, err := local.TriggerAutopilot(view, "intake", task.ID, receipt.Task.Revision, "operator")
	require(t, err)
	second := finishRunFixture(t, local, secondClaim)

	// Both the new completion and each proposed predecessor must have
	// intact canonical ownership records before a retirement can proceed.
	overwriteHistory(t, db, runNamespace(owner), string(first.RunID), []byte("{}"))
	for _, id := range []RunID{first.RunID, second.RunID} {
		_, _, err := local.SupersededAutopilotWorkspaces(owner, task.ID, id)
		assertError(t, err, store.ErrCorrupt)
	}
}

func TestTaskRunsCandidateProvenance(t *testing.T) {
	l, db, _, task, claim := runFixture(t)
	start := fixtureTime.Add(time.Hour)
	run := bindFixtureRun(t, l, claim)
	target := finishRunFixture(t, NewLocal(db, func() time.Time { return start }), claim)

	status, err := l.GetTaskRuns(task.ProjectID, task.ID)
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

func TestTaskRunsBoundedCandidates(t *testing.T) {
	l, _, ledger, task, claim := runFixture(t)
	finishRunFixture(t, l, claim)
	for range MaxTaskRuns {
		finishRunFixture(t, l, takeReservation(t, ledger, task))
	}
	for range MaxTaskRuns {
		other := createTask(t, l, task.ProjectID)
		finishRunFixture(t, l, takeReservation(t, ledger, other))
	}
	status, err := l.GetTaskRuns(task.ProjectID, task.ID)
	require(t, err)
	if !status.Valid() || !status.MoreCandidates || len(status.Candidates) != MaxTaskRuns ||
		len(status.CandidateDetails) != len(status.Candidates) {
		t.Fatalf("status did not bound candidates: %+v", status)
	}
	// A task without a run needs to search past a full page of other tasks'
	// executions before concluding that there is no verified continuation.
	unstarted := createTask(t, l, task.ProjectID)
	empty, err := l.GetTaskRuns(unstarted.ProjectID, unstarted.ID)
	require(t, err)
	if !empty.Valid() || len(empty.Candidates) != 0 || len(empty.CandidateDetails) != 0 {
		t.Fatalf("task without a managed run returned %+v", empty)
	}
}

func TestRunSelectionIgnoresReleasedCandidateAndRejectsDamagedEvidence(t *testing.T) {
	l, db, _, task, claim := runFixture(t)
	target := finishRunFixture(t, l, claim)
	_, err := l.AdvanceRunResources(target.ProjectID, target.RunID, target.ResourceRevision, ResourcesRemoving, resourceFixtureProof())
	require(t, err)
	status, err := l.GetTaskRuns(task.ProjectID, task.ID)
	require(t, err)
	if len(status.Candidates) != 0 {
		t.Fatal("workspace in removal is listed as resumable")
	}
	_, err = findRunAt(t, l, task.ProjectID, task.ID, target.RunID)
	assertError(t, err, ErrRunWorkspace)

	// Keep the harness row readable so the validator must detect that its
	// continuation points to a damaged exact worktree journal.
	overwriteHistory(t, db, resourceNamespace(task.ProjectID), string(target.RunID), []byte("{}"))
	_, err = findRunAt(t, l, task.ProjectID, task.ID, target.RunID)
	assertError(t, err, store.ErrCorrupt)
	_, err = l.GetTaskRuns(task.ProjectID, task.ID)
	assertError(t, err, store.ErrCorrupt)

	err = db.ReadRecords(func(view store.RecordView) error {
		return eachTaskRun(view, project.ID(strings.Repeat("x", 1<<16)), task.ID, nil)
	})
	assertError(t, err, store.ErrInvalid)
}

func TestRunContinuationUsesArchivedHarnessReceipt(t *testing.T) {
	local, db := backendFixture(t)
	spec := resourceFixtureSpec()
	digest := sha256.Sum256([]byte(spec.CommonDir))
	owner := project.ID(hex.EncodeToString(digest[:]))
	enableReservations(t, local, owner)
	task := createTask(t, local, owner)
	ledger := local.Reservations(reservationSettings(t, ""))
	target := finishRunFixture(t, local, takeReservation(t, ledger, task))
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

	resources := findRun(t, local, owner, task.ID, run.ID).Workspace
	assertEqual(t, resources.RunID, target.RunID)
	assertEqual(t, resources.Revision, target.ResourceRevision)
	removed, err := local.AdvanceRunResources(owner, run.ID, resources.Revision, ResourcesRemoving, resources.Worktree)
	require(t, err)
	_, err = local.AdvanceRunResources(owner, run.ID, removed.Revision, ResourcesReleased, removed.Worktree)
	require(t, err)
	stored, err := local.GetRunResources(owner, run.ID)
	require(t, err)
	assertEqual(t, stored.State, ResourcesReleased)
	_, err = findRunAt(t, local, owner, task.ID, run.ID)
	assertError(t, err, ErrRunWorkspace)
	got, err := db.Get(investigationNamespace, string(run.ID))
	require(t, err)
	assertEqual(t, got, legacyRaw)
}

func TestRunSelectionFencesActiveRunDespiteOlderContinuation(t *testing.T) {
	local, db, ledger, task, claim := runFixture(t)
	target := finishRunFixture(t, local, claim)
	another := bindFixtureRun(t, local, takeReservation(t, ledger, task))
	_, granted, err := local.RecordLaunchIntent(task.ProjectID, another.ID, another.Revision, nil)
	require(t, err)
	assertEqual(t, granted, true)
	_, err = findRunAt(t, local, task.ProjectID, task.ID, target.RunID)
	assertError(t, err, ErrRunBusy)
	overwriteHistory(t, db, runBindingNamespace(task.ProjectID), string(another.ClaimID), []byte("broken"))
	_, err = findRunAt(t, local, task.ProjectID, task.ID, target.RunID)
	assertError(t, err, store.ErrCorrupt)
}

func TestTaskRunsNeedTheirTaskAndRows(t *testing.T) {
	local, db, _, task, claim := runFixture(t)
	target := finishRunFixture(t, local, claim)
	_, err := local.GetTaskRuns(task.ProjectID, TaskID(strings.Repeat("0", 32)))
	assertError(t, err, ErrNotFound)
	overwriteHistory(t, db, harnessNamespace(task.ProjectID), string(target.RunID), []byte("broken"))
	_, err = local.GetTaskRuns(task.ProjectID, task.ID)
	assertError(t, err, store.ErrCorrupt)
}

func TestTask60TaskRunsKeepsNewestCandidates(t *testing.T) {
	l, _, ledger, task, claim := runFixture(t)
	var targets []endedRun
	for i := range MaxTaskRuns + 1 {
		if i > 0 {
			claim = takeReservation(t, ledger, task)
		}
		targets = append(targets, finishRunFixture(t, l, claim))
	}
	slices.SortFunc(targets, func(a, b endedRun) int { return strings.Compare(string(a.RunID), string(b.RunID)) })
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
	status, err := l.GetTaskRuns(task.ProjectID, task.ID)
	require(t, err)
	if !status.Valid() || !status.MoreCandidates || !slices.Contains(status.Candidates, newest.RunID) {
		t.Fatalf("candidate window excluded the newest run %s: %v", newest.RunID, status.Candidates)
	}
}

func releaseRunFixture(t *testing.T, local *Local, target endedRun) {
	t.Helper()
	bundle, err := local.AdvanceRunResources(target.ProjectID, target.RunID, target.ResourceRevision, ResourcesRemoving, resourceFixtureProof())
	require(t, err)
	_, err = local.AdvanceRunResources(target.ProjectID, target.RunID, bundle.Revision, ResourcesReleased, resourceFixtureProof())
	require(t, err)
}

func TestTaskRunsListsReleasedRunsWithoutOfferingThem(t *testing.T) {
	l, db, ledger, task, claim := runFixture(t)
	start := fixtureTime.Add(time.Hour)
	released := finishRunFixture(t, NewLocal(db, func() time.Time { return start }), claim)
	releaseRunFixture(t, l, released)
	ready := finishRunFixture(t, NewLocal(db, func() time.Time { return start.Add(time.Hour) }), takeReservation(t, ledger, task))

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
	releaseRunFixture(t, l, endedRun{ProjectID: silent.ProjectID, RunID: silent.ID, ResourceRevision: bundle.Revision})

	status, err := l.GetTaskRuns(task.ProjectID, task.ID)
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

	// History is display only: the released run cannot be reopened.
	_, err = findRunAt(t, l, task.ProjectID, task.ID, released.RunID)
	assertError(t, err, ErrRunWorkspace)

	raw, err := json.Marshal(status)
	require(t, err)
	var wire struct {
		Released []RunID `json:"released_runs"`
	}
	require(t, json.Unmarshal(raw, &wire))
	assertEqual(t, wire.Released, []RunID{released.RunID})
}

func TestTaskRunsBoundsReleasedRunsToNewest(t *testing.T) {
	l, db, ledger, task, claim := runFixture(t)
	oldest := finishRunFixture(t, l, claim)
	releaseRunFixture(t, l, oldest)
	later := NewLocal(db, func() time.Time { return fixtureTime.Add(time.Hour) })
	for range MaxTaskRuns {
		target := finishRunFixture(t, later, takeReservation(t, ledger, task))
		releaseRunFixture(t, l, target)
	}
	status, err := l.GetTaskRuns(task.ProjectID, task.ID)
	require(t, err)
	if !status.Valid() || !status.MoreReleased || status.MoreCandidates || len(status.Candidates) != 0 ||
		len(status.Released) != MaxTaskRuns || len(status.CandidateDetails) != MaxTaskRuns ||
		slices.Contains(status.Released, oldest.RunID) || !slices.IsSorted(status.Released) {
		t.Fatalf("released history was not bounded to the newest runs: %+v", status)
	}
}

func TestTaskRunsRejectsImpossibleReleasedRuns(t *testing.T) {
	task := TaskID(strings.Repeat("a", 32))
	first, second := RunID("run_"+strings.Repeat("1", 32)), RunID("run_"+strings.Repeat("2", 32))
	base := func() TaskRuns {
		return TaskRuns{ProjectID: projectID(1), TaskID: task, Candidates: []RunID{}}
	}
	valid := base()
	valid.Candidates, valid.Released = []RunID{second}, []RunID{first}
	valid.CandidateDetails = map[RunID]RunDetails{first: {Adapter: "codex"}, second: {Adapter: "codex"}}
	if !valid.Valid() {
		t.Fatalf("valid released history rejected: %+v", valid)
	}
	full := base()
	for i := range MaxTaskRuns + 1 {
		full.Released = append(full.Released, RunID("run_"+hex.EncodeToString(sha256.New().Sum([]byte{byte(i)}))[:32]))
	}
	slices.Sort(full.Released)
	for name, change := range map[string]func(*TaskRuns){
		"bad id":                  func(s *TaskRuns) { s.Released = []RunID{"bad"} },
		"duplicate":               func(s *TaskRuns) { s.Released = []RunID{first, first} },
		"unsorted":                func(s *TaskRuns) { s.Released = []RunID{second, first} },
		"also selectable":         func(s *TaskRuns) { s.Candidates, s.Released = []RunID{first}, []RunID{first} },
		"more without full":       func(s *TaskRuns) { s.Released, s.MoreReleased = []RunID{first}, true },
		"over the bound":          func(s *TaskRuns) { s.Released = full.Released },
		"history without details": func(s *TaskRuns) { s.History = []RunID{first} },
		"history without state": func(s *TaskRuns) {
			s.History = []RunID{first}
			s.CandidateDetails = map[RunID]RunDetails{first: {State: "unknown"}}
		},
		"selectable history": func(s *TaskRuns) {
			s.Candidates, s.History = []RunID{first}, []RunID{first}
			s.CandidateDetails = map[RunID]RunDetails{first: {State: DaemonRunRunning}}
		},
		"running candidate": func(s *TaskRuns) {
			s.Candidates = []RunID{first}
			s.CandidateDetails = map[RunID]RunDetails{first: {State: DaemonRunRunning}}
		},
		"short history with more": func(s *TaskRuns) { s.History, s.MoreHistory = []RunID{first}, true },
		"unlisted details": func(s *TaskRuns) {
			s.Released = []RunID{first}
			s.CandidateDetails = map[RunID]RunDetails{second: {}}
		},
	} {
		status := base()
		change(&status)
		if status.Valid() {
			t.Fatalf("%s accepted: %+v", name, status)
		}
	}
}
