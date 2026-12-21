package tracking

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/flow"
	"github.com/contribyard/shipit/internal/harness"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
)

func triggerFixture(t *testing.T, policy string) (*Local, *store.Store, FlowView, project.ID) {
	t.Helper()
	_, db := backendFixture(t)
	local := NewLocal(db, func() time.Time { return fixtureTime })
	owner := projectID(65)
	enableReservations(t, local, owner)
	var def flow.Definition
	require(t, json.Unmarshal([]byte(`{"done":"done","phases":[{"name":"intake","skills":{"inspect":"inspect/SKILL.md"},"autopilot":{"skill":"inspect","harness":"codex","default":"off","concurrency":2`+policy+`}},{"name":"done"}]}`), &def))
	view, err := local.ObserveAutopilots(t.Context(), FlowView{ProjectID: owner, Source: "user", Definition: def}, "", 0)
	require(t, err)
	return local, db, view, owner
}

func TestTriggerAutopilotRunsManuallyWhileToggleIsOff(t *testing.T) {
	local, _, view, owner := triggerFixture(t, `,"retries":2,"backoff":"30s"`)
	assertEqual(t, view.AutopilotLabel("intake"), "off")
	if !view.TriggerReady("intake") || view.TriggerReady("done") || view.TriggerReady("missing") {
		t.Fatal("trigger readiness ignores the declared autopilot")
	}
	add := func(title string) Task {
		t.Helper()
		task, err := local.CreateFlowTask(view, NewTask{Title: title})
		require(t, err)
		return task
	}
	first, second, third := add("First"), add("Second"), add("Third")
	// The automatic scheduler never claims a card while the toggle is off.
	_, _, err := local.SelectAutopilot(view, "intake")
	assertError(t, err, ErrConflict)

	for _, bad := range []struct {
		task     TaskID
		revision uint64
		actor    string
	}{{"", 1, "operator"}, {first.ID, 0, "operator"}, {first.ID, first.Revision, " "}} {
		_, _, err := local.TriggerAutopilot(view, "intake", bad.task, bad.revision, bad.actor)
		assertError(t, err, ErrInvalid)
	}
	_, _, err = local.TriggerAutopilot(view, "done", first.ID, first.Revision, "operator")
	assertError(t, err, ErrConflict)
	_, _, err = local.TriggerAutopilot(view, "intake", first.ID, first.Revision+1, "operator")
	assertError(t, err, ErrConflict)

	claim, task, err := local.TriggerAutopilot(view, "intake", first.ID, first.Revision, "operator")
	require(t, err)
	assertEqual(t, task.ID, first.ID)
	assertEqual(t, claim.TaskID, first.ID)
	if !claim.Autopilot.Manual || claim.Autopilot.Actor != "operator" || claim.Autopilot.Attempt != 1 ||
		claim.Autopilot.Retry.Retries != 2 {
		t.Fatalf("manual claim does not record its trigger and series: %+v", claim.Autopilot)
	}
	// A claimed card cannot be triggered again.
	_, _, err = local.TriggerAutopilot(view, "intake", first.ID, first.Revision, "operator")
	assertError(t, err, ErrConflict)
	run, err := local.BindRun(owner, claim.ID, claim.Revision)
	require(t, err)
	if !run.Manual {
		t.Fatalf("bound run lost the manual marker: %+v", run)
	}
	stored, err := local.GetRun(owner, run.ID)
	require(t, err)
	assertEqual(t, stored.Manual, true)

	_, err = local.UpdateCard(view, second.ID, second.Revision, CardUpdate{Phase: "intake", Status: StatusComplete, Actor: "fixture"}, false)
	require(t, err)
	_, _, err = local.TriggerAutopilot(view, "intake", second.ID, second.Revision+1, "operator")
	assertError(t, err, ErrConflict)

	_, _, err = local.TriggerAutopilot(view, "intake", third.ID, third.Revision, "operator")
	require(t, err)
	fourth := add("Fourth")
	_, _, err = local.TriggerAutopilot(view, "intake", fourth.ID, fourth.Revision, "operator")
	assertError(t, err, ErrReservationCapacity)
}

func TestTriggerAutopilotRefusesPausedAndUntrustedPhases(t *testing.T) {
	for _, scenario := range []string{"paused", "repository paused", "problem", "unavailable"} {
		t.Run(scenario, func(t *testing.T) {
			local, _, view, owner := triggerFixture(t, "")
			task, err := local.CreateFlowTask(view, NewTask{Title: "Refused"})
			require(t, err)
			switch scenario {
			case "paused":
				_, err := local.PauseProjectExecution(owner, 1, "operator")
				require(t, err)
				if !view.TriggerReady("intake") {
					t.Fatal("snapshot readiness changed without a new read")
				}
			case "repository paused":
				view.Source, view.Paused = "repository", []string{"intake"}
			case "problem":
				view.Problem = "Unreadable skill."
			case "unavailable":
				view.ObservationUnavailable = true
			}
			if scenario != "paused" && view.TriggerReady("intake") {
				t.Fatal("untrusted phase reported as ready")
			}
			_, _, err = local.TriggerAutopilot(view, "intake", task.ID, task.Revision, "operator")
			assertError(t, err, ErrConflict)
		})
	}
}

func TestTriggerAutopilotReplacesPendingRetry(t *testing.T) {
	local, db, view, owner := triggerFixture(t, `,"retries":3,"backoff":"30s"`)
	task, err := local.CreateFlowTask(view, NewTask{Title: "Pending retry"})
	require(t, err)
	task.Retry = AutopilotRetry{Attempt: 2, Limit: 3, NotBefore: fixtureTime.Add(time.Hour)}
	change, _ := deliveryWrite(taskNamespace(owner), string(task.ID), task)
	require(t, db.Write([]store.Change{change}, []store.NewEvent{{Namespace: "fixture"}}))
	claim, admitted, err := local.TriggerAutopilot(view, "intake", task.ID, task.Revision, "board operator")
	require(t, err)
	if admitted.Retry != (AutopilotRetry{}) || admitted.Revision != task.Revision+1 || claim.TaskRevision != admitted.Revision ||
		claim.Autopilot.Attempt != 1 {
		t.Fatalf("manual run did not replace the pending retry: %+v %+v", admitted, claim)
	}
	events, err := db.Events(0, 200)
	require(t, err)
	var reset AuditEvent
	for _, event := range events {
		var audit AuditEvent
		if event.Namespace == auditNamespace && json.Unmarshal(event.Data, &audit) == nil && audit.Kind == "task.retry_reset" {
			reset = audit
		}
	}
	if reset.Actor != "board operator" || reset.TaskID != task.ID || reset.Summary != "Manual run replaced pending retry." {
		t.Fatalf("retry reset not audited with the trigger actor: %+v", reset)
	}
	_ = owner
}

func TestAutopilotClaimsCountTheirRetrySeries(t *testing.T) {
	local, db, view, owner := triggerFixture(t, `,"retries":2,"backoff":"30s"`)
	toggled, err := local.ObserveAutopilots(t.Context(), view, "intake", view.Autopilots["intake"].Revision)
	require(t, err)
	task, err := local.CreateFlowTask(toggled, NewTask{Title: "Series"})
	require(t, err)
	// A stored series that outlived a smaller policy stays within its limit.
	task.Retry = AutopilotRetry{Attempt: 5, Limit: 5, NotBefore: fixtureTime}
	change, _ := deliveryWrite(taskNamespace(owner), string(task.ID), task)
	require(t, db.Write([]store.Change{change}, []store.NewEvent{{Namespace: "fixture"}}))
	claim, _, err := local.SelectAutopilot(toggled, "intake")
	require(t, err)
	if claim.Autopilot.Attempt != 3 || claim.Autopilot.Manual || claim.Autopilot.Actor != "" {
		t.Fatalf("automatic claim attempt: %+v", claim.Autopilot)
	}
	series := claim.Autopilot.Retry
	for _, bad := range []autopilotClaim{
		{Manual: true, Retry: series, Attempt: 1}, {Actor: "operator", Retry: series, Attempt: 1}, {Attempt: 1},
		{Attempt: 4, Retry: series}, {Attempt: -1, Retry: series}, {Manual: true, Actor: "operator", Attempt: 1},
		{Manual: true, Actor: "operator", Retry: series}, {Manual: true, Actor: " ", Retry: series, Attempt: 1},
	} {
		candidate := claim.Autopilot
		candidate.Manual, candidate.Actor, candidate.Attempt, candidate.Retry = bad.Manual, bad.Actor, bad.Attempt, bad.Retry
		if candidate.valid() {
			t.Fatalf("invalid claim accepted: %+v", candidate)
		}
	}
	for _, good := range []autopilotClaim{{Retry: series}, {Retry: series, Attempt: 3}, {Manual: true, Actor: "operator", Retry: series, Attempt: 1}, {}} {
		candidate := claim.Autopilot
		candidate.Manual, candidate.Actor, candidate.Attempt, candidate.Retry = good.Manual, good.Actor, good.Attempt, good.Retry
		if !candidate.valid() {
			t.Fatalf("valid claim rejected: %+v", candidate)
		}
	}
}

func finishAutopilotRun(t *testing.T, local *Local, claim Reservation, completion HarnessCompletion, report *CardUpdate, view FlowView) Run {
	t.Helper()
	run, bundle := readyHarnessRun(t, local, claim)
	_, launch, err := local.RecordHarnessLaunch(claim.ProjectID, run.ID, run.Revision, bundle.Revision, "codex", nil)
	require(t, err)
	if report != nil {
		report.RunID = run.ID
		_, err := local.UpdateCard(view, claim.TaskID, claim.TaskRevision+1, *report, true)
		require(t, err)
	}
	if completion.Stdout == (HarnessOutput{}) {
		completion.Stdout, completion.Stderr = HarnessOutput{Unavailable: true}, HarnessOutput{Unavailable: true}
	}
	if completion.Result == nil {
		completion.Result = &harness.Result{Status: harness.ResultSuccess, Continuation: harness.Continuation{SessionID: nativeFixtureID}}
		completion.Observations = []harness.EventKind{harness.EventResult}
	}
	_, err = local.FinishHarnessExecution(launch, completion)
	require(t, err)
	removing, err := local.AdvanceRunResources(claim.ProjectID, run.ID, bundle.Revision, ResourcesRemoving, bundle.Worktree)
	require(t, err)
	_, err = local.AdvanceRunResources(claim.ProjectID, run.ID, removing.Revision, ResourcesReleased, bundle.Worktree)
	require(t, err)
	return run
}

func TestNativeStatusReportsRunOutcomes(t *testing.T) {
	local, db, view, owner := triggerFixture(t, `,"retries":2,"backoff":"30s"`)
	toggled, err := local.ObserveAutopilots(t.Context(), view, "intake", view.Autopilots["intake"].Revision)
	require(t, err)
	task, err := local.CreateFlowTask(toggled, NewTask{Title: "Outcomes"})
	require(t, err)
	code := func(value int) *int { return &value }

	// Run 1 exits cleanly without a report, run 2 exits non-zero and run 3
	// times out, exhausting the series of three runs.
	completions := []HarnessCompletion{
		{Outcome: HarnessSucceeded, ExitCode: code(0)},
		{Outcome: HarnessExitFailed, ExitCode: code(2)},
		{Outcome: HarnessTimedOut, ExitCode: code(-1)},
	}
	var runs []Run
	for i, completion := range completions {
		if i > 0 {
			current, err := local.GetTask(owner, task.ID)
			require(t, err)
			current.Retry.NotBefore = fixtureTime
			change, _ := deliveryWrite(taskNamespace(owner), string(task.ID), current)
			require(t, db.Write([]store.Change{change}, []store.NewEvent{{Namespace: "fixture"}}))
		}
		claim, _, err := local.SelectAutopilot(toggled, "intake")
		require(t, err)
		runs = append(runs, finishAutopilotRun(t, local, claim, completion, nil, toggled))
	}
	failed, err := local.GetTask(owner, task.ID)
	require(t, err)
	if failed.Status != StatusFailed || failed.FailedRuns != (RunCount{3, 3}) || !failed.Valid() {
		t.Fatalf("exhausted series did not record its runs: %+v", failed)
	}
	snapshot, err := local.OverviewWithFlow(t.Context(), OverviewRequest{ProjectID: owner, Phase: "intake"}, toggled.Definition)
	require(t, err)
	if len(snapshot.Cards) != 1 || snapshot.Cards[0].FailedRuns != (RunCount{3, 3}) || !snapshot.Matches(snapshot.OverviewRequest) {
		t.Fatalf("board card lacks failed runs: %+v", snapshot.Cards)
	}

	// A manual run replaces the series and records its report.
	moved, err := local.UpdateCard(toggled, task.ID, failed.Revision, CardUpdate{Phase: "intake", Status: StatusQueued, Actor: "operator"}, false)
	require(t, err)
	if moved.Task.FailedRuns != (RunCount{}) {
		t.Fatalf("card move kept failed runs: %+v", moved.Task)
	}
	claim, _, err := local.TriggerAutopilot(toggled, "intake", task.ID, moved.Task.Revision, "operator")
	require(t, err)
	runs = append(runs, finishAutopilotRun(t, local, claim, HarnessCompletion{Outcome: HarnessSucceeded, ExitCode: code(0)},
		&CardUpdate{Status: StatusComplete, Actor: "fixture", Summary: "Done."}, toggled))

	status, err := local.GetNativeStatus(owner, task.ID)
	require(t, err)
	if !status.Valid() {
		t.Fatalf("native status invalid: %+v", status)
	}
	want := []NativeCandidateDetails{
		{Outcome: RunFailed, Attempt: 1, Limit: 3, Reason: "exited without a task report"},
		{Outcome: RunFailed, Attempt: 2, Limit: 3, Reason: "exited with code 2 without a task report"},
		{Outcome: RunTimedOut, Attempt: 3, Limit: 3, Reason: "harness timed out"},
		{Outcome: RunReported, Manual: true, Attempt: 1, Limit: 3},
	}
	for i, run := range runs {
		got := status.CandidateDetails[run.ID]
		got.Adapter, got.Phase, got.StartedAt = "", "", time.Time{}
		assertEqual(t, got, want[i])
	}
	done, err := local.GetTask(owner, task.ID)
	require(t, err)
	if done.FailedRuns != (RunCount{}) {
		t.Fatalf("report kept failed runs: %+v", done)
	}
}

func TestFailedRunsRecordDisabledRetriesOnly(t *testing.T) {
	for _, scenario := range []string{"disabled", "canceled", "explicit"} {
		t.Run(scenario, func(t *testing.T) {
			policy := `,"retries":0,"script":"./fixture.sh"`
			local, _, view, owner := triggerFixture(t, policy)
			toggled, err := local.ObserveAutopilots(t.Context(), view, "intake", view.Autopilots["intake"].Revision)
			require(t, err)
			task, err := local.CreateFlowTask(toggled, NewTask{Title: "Single run"})
			require(t, err)
			zero, signaled := 0, -1
			completion := HarnessCompletion{Outcome: HarnessSucceeded, ExitCode: &zero}
			var claim Reservation
			switch scenario {
			case "explicit":
				claim, _, err = local.ReserveScriptRun(toggled, "intake", task.ID)
			case "canceled":
				completion = HarnessCompletion{Outcome: HarnessCanceled, ExitCode: &signaled}
				fallthrough
			default:
				claim, _, err = local.SelectAutopilot(toggled, "intake")
			}
			require(t, err)
			run := finishAutopilotRun(t, local, claim, completion, nil, toggled)
			failed, err := local.GetTask(owner, task.ID)
			require(t, err)
			want := RunCount{}
			if scenario == "disabled" {
				want = RunCount{1, 1}
			}
			if failed.Status != StatusFailed || failed.FailedRuns != want {
				t.Fatalf("failed runs after %s: %+v", scenario, failed)
			}
			status, err := local.GetNativeStatus(owner, task.ID)
			require(t, err)
			details := status.CandidateDetails[run.ID]
			switch scenario {
			case "explicit":
				if details.Attempt != 0 || details.Limit != 0 || details.Outcome != RunFailed {
					t.Fatalf("explicit run is not a retry series: %+v", details)
				}
			case "canceled":
				if details.Outcome != RunFailed || details.Reason != "run was canceled" {
					t.Fatalf("canceled run outcome: %+v", details)
				}
			}
		})
	}
}

func TestFailedRunsValidity(t *testing.T) {
	local, _, view, _ := triggerFixture(t, "")
	task, err := local.CreateFlowTask(view, NewTask{Title: "Validity"})
	require(t, err)
	task.Status = StatusFailed
	for _, count := range []RunCount{{1, 1}, {6, 6}, {11, 11}} {
		task.FailedRuns = count
		if !task.Valid() {
			t.Fatalf("rejected %+v", count)
		}
	}
	for _, count := range []RunCount{{0, 1}, {3, 2}, {12, 12}, {-1, 1}} {
		task.FailedRuns = count
		if task.Valid() {
			t.Fatalf("accepted %+v", count)
		}
	}
	snapshot := OverviewSnapshot{OverviewRequest: OverviewRequest{ProjectID: task.ProjectID, Phase: "intake"},
		Cards: []OverviewCard{{TaskID: task.ID, Revision: 1, Title: "Card", Status: StatusFailed, FailedRuns: RunCount{3, 2}}}}
	if snapshot.Matches(snapshot.OverviewRequest) {
		t.Fatal("snapshot accepted an impossible run count")
	}
	// Status other than failed never shows a run count on the board.
	task.Status, task.FailedRuns = StatusQueued, RunCount{2, 2}
	if card := (OverviewSnapshot{OverviewRequest: OverviewRequest{Phase: "intake"}}).card(task); card.FailedRuns != (RunCount{}) {
		t.Fatalf("non-failed card shows runs: %+v", card)
	}
}

func TestNativeStatusDecodesOlderAndRejectsImpossibleOutcomes(t *testing.T) {
	run := RunID("run_" + "0123456789abcdef0123456789abcdef")
	older := `{"project_id":"` + string(projectID(65)) + `","task_id":"0123456789abcdef0123456789abcdef","candidate_runs":["` + string(run) +
		`"],"candidate_details":{"` + string(run) + `":{"adapter":"codex","phase":"intake"}}}`
	var status NativeStatus
	require(t, json.Unmarshal([]byte(older), &status))
	if !status.Valid() || status.CandidateDetails[run].Outcome != "" || status.CandidateDetails[run].Attempt != 0 {
		t.Fatalf("older reply not accepted: %+v", status)
	}
	for _, details := range []NativeCandidateDetails{
		{Outcome: "crashed"}, {Attempt: 2, Limit: 1}, {Attempt: 1}, {Limit: 1}, {Attempt: 12, Limit: 12}, {Attempt: -1, Limit: 1},
		{Reason: "two\nlines"}, {Reason: string(make([]byte, MaxRunReason+1))}, {Reason: "\xff"},
	} {
		status.CandidateDetails[run] = details
		if status.Valid() {
			t.Fatalf("accepted %+v", details)
		}
	}
	status.CandidateDetails[run] = NativeCandidateDetails{Outcome: RunTimedOut, Manual: true, Attempt: 6, Limit: 6, Reason: "harness timed out"}
	if !status.Valid() {
		t.Fatal("rejected a complete outcome")
	}
}

func TestRunOutcomeFromProcessAndDamagedMarker(t *testing.T) {
	signaled, failed := -1, 3
	for _, c := range []struct {
		completion HarnessCompletion
		outcome    RunOutcome
		reason     string
	}{
		{HarnessCompletion{Outcome: HarnessExitFailed, ExitCode: &signaled}, RunFailed, "terminated by a signal without a task report"},
		{HarnessCompletion{Outcome: HarnessExitFailed, ExitCode: &failed}, RunFailed, "exited with code 3 without a task report"},
	} {
		outcome, reason := processOutcome(c.completion)
		if outcome != c.outcome || reason != c.reason || len(reason) > MaxRunReason {
			t.Fatalf("outcome of %+v: %s %q", c.completion, outcome, reason)
		}
	}

	local, db, view, owner := triggerFixture(t, "")
	task, err := local.CreateFlowTask(view, NewTask{Title: "Damaged marker"})
	require(t, err)
	claim, _, err := local.TriggerAutopilot(view, "intake", task.ID, task.Revision, "operator")
	require(t, err)
	zero := 0
	run := finishAutopilotRun(t, local, claim, HarnessCompletion{Outcome: HarnessSucceeded, ExitCode: &zero}, nil, view)
	require(t, db.Write([]store.Change{{Namespace: cardRunNamespace(owner, task.ID), Key: string(run.ID), Value: []byte("broken")}},
		[]store.NewEvent{{Namespace: "fixture"}}))
	_, err = local.GetNativeStatus(owner, task.ID)
	assertError(t, err, store.ErrCorrupt)
}

func TestNativeStatusKeepsHistoryWithoutVerifiedContinuation(t *testing.T) {
	for _, tc := range []struct {
		name    string
		outcome HarnessOutcome
		session string
		state   DaemonRunState
		want    error
	}{
		{"start failed", HarnessStartFailed, "", DaemonRunUnavailable, ErrNativeMissing},
		{"malformed session", HarnessSucceeded, "older-unverified-id", DaemonRunUnavailable, ErrNativeInvalid},
		{"uncertain stop", HarnessUncertain, nativeFixtureID, DaemonRunUncertain, ErrNativeBusy},
	} {
		t.Run(tc.name, func(t *testing.T) {
			local, _, view, owner := triggerFixture(t, "")
			task, err := local.CreateFlowTask(view, NewTask{Title: "Keep attached history"})
			require(t, err)
			claim, _, err := local.TriggerAutopilot(view, "intake", task.ID, task.Revision, "fixture")
			require(t, err)
			run, bundle := readyHarnessRun(t, local, claim)
			_, launch, err := local.RecordHarnessLaunch(owner, run.ID, run.Revision, bundle.Revision, "codex", nil)
			require(t, err)
			completion := HarnessCompletion{Outcome: tc.outcome}
			if tc.session != "" {
				exit := 0
				completion.ExitCode = &exit
				completion.Observations = []harness.EventKind{harness.EventResult}
				completion.Stdout, completion.Stderr = HarnessOutput{Unavailable: true}, HarnessOutput{Unavailable: true}
				completion.Result = &harness.Result{Status: harness.ResultSuccess, Continuation: harness.Continuation{SessionID: tc.session}}
			}
			_, err = local.FinishHarnessExecution(launch, completion)
			require(t, err)
			status, err := local.GetNativeStatus(owner, task.ID)
			require(t, err)
			if !status.Valid() || len(status.History) != 1 || status.History[0] != run.ID ||
				len(status.Candidates) != 0 || status.CandidateDetails[run.ID].State != tc.state {
				t.Fatalf("historical association missing or resumable: %+v", status)
			}
			_, _, err = local.FindNativeTarget(owner, task.ID, run.ID)
			assertError(t, err, tc.want)
			if tc.outcome == HarnessStartFailed && status.CandidateDetails[run.ID].Reason != "harness could not start" {
				t.Fatalf("unexpected start failure details: %+v", status.CandidateDetails[run.ID])
			}
		})
	}
}
