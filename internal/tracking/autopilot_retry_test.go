package tracking

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/flow"
	"github.com/contribyard/shipit/internal/store"
)

func TestAutopilotProcessRetries(t *testing.T) {
	for _, scenario := range []string{"exhausted", "success", "skill failure", "skill failure with destination", "move", "disabled", "uncertain", "canceled"} {
		t.Run(scenario, func(t *testing.T) {
			_, db := backendFixture(t)
			now := fixtureTime
			local := NewLocal(db, func() time.Time { return now })
			owner := projectID(55)
			enableReservations(t, local, owner)
			var def flow.Definition
			policy := ""
			if scenario == "disabled" {
				policy = `,"retries":0`
			}
			if scenario == "success" {
				policy = `,"retries":3,"backoff":"30s"`
			}
			err := json.Unmarshal([]byte(`{"done":"ship","phases":[{"name":"intake","skills":{"inspect":"inspect/SKILL.md"},"autopilot":{"skill":"inspect","harness":"codex","default":"on"`+policy+`}},{"name":"ship"}]}`), &def)
			require(t, err)
			view, err := local.ObserveAutopilots(t.Context(), FlowView{ProjectID: owner, Source: "user", Definition: def}, "", 0)
			require(t, err)
			task, err := local.CreateFlowTask(view, NewTask{Title: "Retry candidate"})
			require(t, err)
			for attempt := 1; attempt <= 5; attempt++ {
				claim, _, err := local.SelectAutopilot(view, "intake")
				require(t, err)
				assertEqual(t, claim.TaskID, task.ID)
				run, bundle := readyHarnessRun(t, local, claim)
				_, launch, err := local.RecordHarnessLaunch(owner, run.ID, run.Revision, bundle.Revision, "codex", nil)
				require(t, err)
				exitCode := 1
				completion := HarnessCompletion{Outcome: HarnessExitFailed, ExitCode: &exitCode, Stdout: HarnessOutput{Unavailable: true}, Stderr: HarnessOutput{Unavailable: true}}
				switch scenario {
				case "success":
					exitCode, completion.Outcome = 0, HarnessMissingResult
				case "uncertain":
					completion.Outcome = HarnessUncertain
				case "canceled":
					completion.Outcome = HarnessCanceled
				}
				report := scenario == "success" && attempt == 3 || strings.HasPrefix(scenario, "skill failure")
				if report {
					status := StatusComplete
					if strings.HasPrefix(scenario, "skill failure") {
						status = StatusFailed
					}
					input := CardUpdate{Status: status, Actor: "fixture", Summary: "Terminal skill report", RunID: run.ID}
					if scenario == "skill failure with destination" {
						input.Phase, input.DestinationStatus = "intake", StatusRunning
					}
					_, err = local.UpdateCard(view, task.ID, claim.TaskRevision+1, input, true)
					require(t, err)
				}
				_, err = local.FinishHarnessExecution(launch, completion)
				require(t, err)
				if scenario != "uncertain" {
					removing, err := local.AdvanceRunResources(owner, run.ID, bundle.Revision, ResourcesRemoving, bundle.Worktree)
					require(t, err)
					_, err = local.AdvanceRunResources(owner, run.ID, removing.Revision, ResourcesReleased, bundle.Worktree)
					require(t, err)
				}
				current, err := local.GetTask(owner, task.ID)
				require(t, err)
				entries, err := local.ListInboxEntries(owner, InboxFilter{}, PageRequest{})
				require(t, err)
				if report {
					want := StatusComplete
					switch scenario {
					case "skill failure":
						want = StatusFailed
					case "skill failure with destination":
						want = StatusRunning
					}
					assertEqual(t, current.Status, want)
					assertEqual(t, len(entries.Items), 0)
					return
				}
				if attempt == 5 || scenario == "disabled" || scenario == "uncertain" || scenario == "canceled" {
					assertEqual(t, current.Status, StatusFailed)
					assertEqual(t, len(entries.Items), 1)
					assertEqual(t, current.Retry, AutopilotRetry{})
					if scenario == "uncertain" {
						active, err := local.Reservations(config.Config{}).ActiveForTask(owner, task.ID)
						require(t, err)
						assertEqual(t, active.ID, claim.ID)
					}
					if attempt == 5 && !strings.Contains(entries.Items[0].Message, "5 attempts") {
						t.Fatalf("missing attempt count: %+v", entries.Items[0])
					}
					return
				}
				if current.Status != StatusQueued {
					t.Fatalf("attempt %d left card %s, want queued", attempt, current.Status)
				}
				assertEqual(t, len(entries.Items), 0)
				assertEqual(t, current.Retry.Attempt, attempt)
				if attempt == 1 {
					path := filepath.Join(t.TempDir(), "retry.db")
					require(t, db.Backup(path))
					local = NewLocal(openFixture(t, path), func() time.Time { return now })
					require(t, local.RecoverInterruptedExecutions(t.Context()))
				}
				if scenario == "move" {
					_, err := local.UpdateCard(view, task.ID, current.Revision, CardUpdate{Phase: "intake", Status: StatusQueued, Actor: "fixture"}, false)
					require(t, err)
					claim, _, err := local.SelectAutopilot(view, "intake")
					require(t, err)
					assertEqual(t, claim.TaskID, task.ID)
					return
				}
				delay := time.Minute
				if scenario == "success" {
					delay = 30 * time.Second
				}
				now = now.Add(delay<<uint(attempt-1) - time.Nanosecond)
				claim, _, err = local.SelectAutopilot(view, "intake")
				require(t, err)
				assertEqual(t, claim, Reservation{})
				now = now.Add(time.Nanosecond)
			}
		})
	}
}

func TestAutopilotPrerequisiteTransitions(t *testing.T) {
	local, db := backendFixture(t)
	owner := projectID(55)
	enableReservations(t, local, owner)
	def := flow.Definition{Done: "ship", Phases: []flow.Phase{
		{Name: "intake", Skills: map[string]string{"inspect": "inspect/SKILL.md"}, Autopilot: &flow.Autopilot{
			Skill: "inspect", Harness: "codex", Default: "off",
		}}, {Name: "ship"},
	}}
	view, err := local.ObserveAutopilots(t.Context(), FlowView{ProjectID: owner, Source: "user", Definition: def}, "", 0)
	require(t, err)
	add := func(title string) Task {
		task, err := local.CreateFlowTask(view, NewTask{Title: title})
		require(t, err)
		return task
	}
	move := func(task Task, phase Phase, status Status) Task {
		got, err := local.UpdateCard(view, task.ID, task.Revision, CardUpdate{Phase: phase, Status: status, Actor: "fixture"}, false)
		require(t, err)
		return got.Task
	}
	prerequisite := move(add("Prerequisite"), "ship", StatusFailed)
	automatic, overridden, manual := add("Automatic"), add("Overridden"), move(add("Manual"), "intake", StatusBlocked)
	for _, task := range []Task{automatic, overridden, manual} {
		require(t, local.AddDependency(owner, task.ID, prerequisite.ID))
	}

	reconcile := func() {
		require(t, local.ReconcileAutopilotPrerequisites(t.Context(), view))
	}
	reconcile()
	for _, task := range []Task{automatic, overridden} {
		got, err := local.GetTask(owner, task.ID)
		require(t, err)
		assertEqual(t, got.Status, StatusBlocked)
	}
	seen := false
	require(t, db.ReadRecords(func(records store.RecordView) error {
		for _, row := range records.Events(0, MaxPageSize) {
			if row.Namespace != auditNamespace {
				continue
			}
			var event AuditEvent
			require(t, json.Unmarshal(row.Data, &event))
			if event.TaskID == automatic.ID && event.Status == StatusBlocked {
				seen = strings.Contains(event.Summary, string(prerequisite.ID)) && strings.Contains(event.Summary, "ship/failed") && event.Actor != ""
			}
		}
		return nil
	}))
	assertEqual(t, seen, true)
	got, err := local.GetTask(owner, overridden.ID)
	require(t, err)
	overridden = move(got, "intake", StatusBlocked)
	move(prerequisite, "ship", StatusComplete)
	reconcile()
	got, err = local.GetTask(owner, automatic.ID)
	require(t, err)
	assertEqual(t, got.Status, StatusQueued)
	for _, task := range []Task{manual, overridden} {
		got, err := local.GetTask(owner, task.ID)
		require(t, err)
		assertEqual(t, got.Status, StatusBlocked)
		assertEqual(t, got.Revision, task.Revision)
	}
}

func TestBackgroundPrerequisitesKeepCardCommandsValid(t *testing.T) {
	local, db := backendFixture(t)
	owner := projectID(56)
	enableReservations(t, local, owner)
	view, err := local.ObserveAutopilots(t.Context(), FlowView{ProjectID: owner, Source: "user", Definition: flow.Definition{
		Done: "ship", Phases: []flow.Phase{
			{Name: "intake", Skills: map[string]string{"inspect": "inspect/SKILL.md"}, Autopilot: &flow.Autopilot{Skill: "inspect", Harness: "codex"}},
			{Name: "ship"},
		},
	}}, "", 0)
	require(t, err)
	dependent, err := local.CreateFlowTask(view, NewTask{Title: "Dependent card"})
	require(t, err)
	prerequisite, err := local.CreateFlowTask(view, NewTask{Title: "Prerequisite card", Phase: "ship"})
	require(t, err)
	require(t, local.AddDependency(owner, dependent.ID, prerequisite.ID))
	unrelated, err := local.CreateFlowTask(view, NewTask{Title: "Independent card"})
	require(t, err)

	started, release := make(chan struct{}), make(chan struct{})
	racing := NewLocal(db, func() time.Time {
		started <- struct{}{}
		<-release
		return fixtureTime
	})
	defer close(release)
	results := make(chan error, 3)
	go func() {
		_, err := racing.CreateFlowTask(view, NewTask{Title: "Concurrent create"})
		results <- err
	}()
	move := func(task Task) {
		_, err := racing.UpdateCard(view, task.ID, task.Revision, CardUpdate{Phase: "intake", Status: StatusBlocked, Actor: "operator"}, false)
		results <- err
	}
	go move(unrelated)
	go move(dependent)
	for range 3 {
		<-started
	}
	require(t, local.ReconcileAutopilotPrerequisites(t.Context(), view))
	for range 3 {
		release <- struct{}{}
	}
	var conflicts int
	for range 3 {
		err := <-results
		if err == ErrConflict {
			conflicts++
		} else {
			require(t, err)
		}
	}
	assertEqual(t, conflicts, 1)
	moved, err := local.GetTask(owner, unrelated.ID)
	require(t, err)
	assertEqual(t, moved.Status, StatusBlocked)
	assertEqual(t, moved.Revision, unrelated.Revision+1)
	blocked, err := local.GetTask(owner, dependent.ID)
	require(t, err)
	assertEqual(t, blocked.Status, StatusBlocked)
	assertEqual(t, blocked.Revision, dependent.Revision+1)
}

func TestAutopilotPrerequisiteWriteFences(t *testing.T) {
	local, db := backendFixture(t)
	owner := projectID(57)
	enableReservations(t, local, owner)
	view := FlowView{ProjectID: owner, Source: "user", Definition: flow.Definition{Done: "ship", Phases: []flow.Phase{
		{Name: "intake", Skills: map[string]string{"inspect": "inspect/SKILL.md"}, Autopilot: &flow.Autopilot{Skill: "inspect", Harness: "codex"}},
		{Name: "ship"},
	}}}
	card, err := local.CreateFlowTask(view, NewTask{Title: "Unchanged queue entry"})
	require(t, err)
	prerequisite, err := local.CreateFlowTask(view, NewTask{Title: "Ship prerequisite", Phase: "ship"})
	require(t, err)
	require(t, local.AddDependency(owner, card.ID, prerequisite.ID))
	require(t, local.ensureDependencyPlacements())
	rule := autopilotClaim{Done: "ship"}
	write := func(snapshot FlowView, seen Task) error {
		return local.reconcilePrerequisiteCard(t.Context(), snapshot, seen, rule, fixtureTime)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	assertError(t, local.ReconcileAutopilotPrerequisites(ctx, view), context.Canceled)
	missing := view
	missing.ObservationUnavailable = true
	require(t, local.ReconcileAutopilotPrerequisites(t.Context(), missing))
	drifted := view
	drifted.AcceptedDigest = strings.Repeat("a", 64)
	assertError(t, write(drifted, card), ErrConflict)
	stale := card
	stale.Revision++
	assertError(t, write(view, stale), ErrConflict)

	placement := dependencyPlacementKey(prerequisite, "ship", true)
	corrupt := func(namespace, key string) {
		require(t, db.Write([]store.Change{{Namespace: namespace, Key: key, Value: []byte("corrupt")}}, []store.NewEvent{{Namespace: "fixture"}}))
	}
	remove := func(namespace, key string) {
		require(t, db.Write([]store.Change{{Namespace: namespace, Key: key, Delete: true}}, []store.NewEvent{{Namespace: "fixture"}}))
	}
	control, _, err := readProjectExecution(db, owner)
	require(t, err)
	corrupt(executionNamespace, string(owner))
	assertError(t, local.ReconcileAutopilotPrerequisites(t.Context(), view), store.ErrCorrupt)
	restore, audit := deliveryWrite(executionNamespace, string(owner), control)
	require(t, db.Write([]store.Change{restore}, []store.NewEvent{audit}))
	corrupt(dependencyPlacementNamespace, placement)
	assertError(t, write(view, card), store.ErrCorrupt)
	assertError(t, local.ReconcileAutopilotPrerequisites(t.Context(), view), store.ErrCorrupt)
	remove(dependencyPlacementNamespace, placement)
	_, err = local.UpdateCard(view, prerequisite.ID, prerequisite.Revision, CardUpdate{
		Phase: "ship", Status: StatusComplete, Actor: "operator",
	}, false)
	require(t, err)
	require(t, write(view, card))
	state, err := local.PauseProjectExecution(owner, 1, "operator")
	require(t, err)
	assertEqual(t, state.State, ExecutionPaused)
	require(t, write(view, card))

	corrupt(relationshipNamespace, string(owner))
	assertError(t, local.ReconcileAutopilotPrerequisites(t.Context(), view), store.ErrCorrupt)
	_, err = local.EnableProjectExecution(owner, state.Revision, "operator")
	require(t, err)
	assertError(t, write(view, card), store.ErrCorrupt)
	remove(relationshipNamespace, string(owner))
	corrupt(dependencyPlacementNamespace, dependencyPlacementBackfilled)
	assertError(t, local.ReconcileAutopilotPrerequisites(t.Context(), view), store.ErrCorrupt)
	got, err := local.GetTask(owner, card.ID)
	require(t, err)
	assertEqual(t, got.Revision, card.Revision)
}

func TestAutopilotPrerequisiteScanPaginates(t *testing.T) {
	local, db := backendFixture(t)
	owner := projectID(58)
	enableReservations(t, local, owner)
	view := FlowView{ProjectID: owner, Definition: flow.Definition{Done: "ship", Phases: []flow.Phase{
		{Name: "intake", Skills: map[string]string{"inspect": "inspect/SKILL.md"}, Autopilot: &flow.Autopilot{Skill: "inspect", Harness: "codex"}},
		{Name: "ship"},
	}}}
	var changes []store.Change
	var card, prerequisite Task
	for i := 1; i <= MaxPageSize+1; i++ {
		card = Task{ID: TaskID(fmt.Sprintf("%032x", i)), ProjectID: owner, Title: "Queued fixture", FlowCard: true,
			Priority: P4, Revision: 1, Phase: "intake", Status: StatusQueued, CreatedAt: fixtureTime, UpdatedAt: fixtureTime}
		if i == 1 {
			card.Phase = "ship"
			prerequisite = card
		}
		change, _ := deliveryWrite(taskNamespace(owner), string(card.ID), card)
		changes = append(changes, change)
	}
	require(t, db.Write(changes, []store.NewEvent{{Namespace: "fixture"}}))
	require(t, local.AddDependency(owner, card.ID, prerequisite.ID))
	require(t, local.ReconcileAutopilotPrerequisites(t.Context(), view))
	got, err := local.GetTask(owner, card.ID)
	require(t, err)
	assertEqual(t, got.Status, StatusBlocked)
}
