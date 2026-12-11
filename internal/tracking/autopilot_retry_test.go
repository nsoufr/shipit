package tracking

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"

	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/flow"
	"github.com/contribyard/shipit/internal/harness"
	"github.com/contribyard/shipit/internal/project"

	"github.com/contribyard/shipit/internal/store"
)

func TestAutopilotProcessRetries(t *testing.T) {
	for _, scenario := range []string{"exhausted", "maximum", "explicit", "content edit", "harness failure", "terminal harness failure", "timeout", "inbox retry", "inbox exhaustion", "inbox explicit move", "inbox explicit complete", "inbox label edit", "success", "skill failure", "skill failure with destination", "move", "disabled", "uncertain", "canceled"} {
		t.Run(scenario, func(t *testing.T) {
			_, db := backendFixture(t)
			now := fixtureTime
			local := NewLocal(db, func() time.Time { return now })
			owner := projectID(55)
			enableReservations(t, local, owner)
			var def flow.Definition
			policy := ""
			total := 6
			switch scenario {
			case "maximum":
				policy, total = `,"retries":10,"backoff":"1h"`, 11
			case "inbox exhaustion":
				policy = `,"retries":1`
				total = 2
			}
			if scenario == "disabled" {
				policy = `,"retries":0`
			}
			if scenario == "success" {
				policy = `,"retries":3,"backoff":"30s"`
			}
			err := json.Unmarshal([]byte(`{"done":"ship","phases":[{"name":"intake","skills":{"inspect":"inspect/SKILL.md"},"autopilot":{"skill":"inspect","harness":"codex","default":"on","script":"./fixture.sh"`+policy+`}},{"name":"ship"}]}`), &def)
			require(t, err)
			view, err := local.ObserveAutopilots(t.Context(), FlowView{ProjectID: owner, Source: "user", Definition: def}, "", 0)
			require(t, err)
			task, err := local.CreateFlowTask(view, NewTask{Title: "Retry candidate"})
			require(t, err)
			// Simulate the last scheduled retry independently of the default
			// budget so this test exercises the running-to-failed inbox fence.
			start := 1
			if scenario == "inbox exhaustion" {
				task.Retry = AutopilotRetry{Attempt: 1, Limit: 1, NotBefore: now}
				change, _ := deliveryWrite(taskNamespace(owner), string(task.ID), task)
				require(t, db.Write([]store.Change{change}, []store.NewEvent{{Namespace: "fixture"}}))
				start = 2
			}
			for attempt := start; attempt <= total; attempt++ {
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
				case "harness failure", "terminal harness failure":
					exitCode, completion.Outcome = 0, HarnessReportedFailure
					completion.Result = &harness.Result{Status: harness.ResultFailure}
					completion.Observations = []harness.EventKind{harness.EventResult}
				case "uncertain":
					completion.Outcome = HarnessUncertain
				case "canceled":
					completion.Outcome = HarnessCanceled
				case "timeout":
					completion.Outcome = HarnessTimedOut
				}
				report := scenario == "terminal harness failure" || scenario == "success" && attempt == 3 || strings.HasPrefix(scenario, "skill failure")
				if report {
					status := StatusComplete
					if strings.HasPrefix(scenario, "skill failure") {
						status = StatusFailed
					}
					input := CardUpdate{Status: status, Actor: "fixture", Summary: "Terminal skill report", RunID: run.ID}
					if scenario == "skill failure with destination" || scenario == "terminal harness failure" {
						input.Phase, input.DestinationStatus = "intake", StatusRunning
					}
					_, err = local.UpdateCard(view, task.ID, claim.TaskRevision+1, input, true)
					require(t, err)
				}
				if scenario == "content edit" && attempt == 2 {
					current, err := local.GetTask(owner, task.ID)
					require(t, err)
					edited, err := local.UpdateTask(owner, task.ID, current.Revision, TaskDraft{Title: "Edited running card"})
					require(t, err)
					assertEqual(t, edited.Retry, current.Retry)
				}
				inboxRace := scenario == "inbox retry" || scenario == "inbox exhaustion" || strings.HasPrefix(scenario, "inbox explicit") || scenario == "inbox label edit"
				var created chan error
				var resume chan struct{}
				if inboxRace {
					reached := make(chan struct{})
					resume = make(chan struct{})
					defer func() {
						if resume != nil {
							close(resume)
						}
					}()
					created = make(chan error, 1)
					release := resume
					// Use the store currently owning the card, including after recovery.
					writer := NewLocal(local.db, func() time.Time {
						close(reached)
						<-release
						return now
					})
					go func() {
						_, err := writer.CreateInboxEntry(owner, InboxDraft{Kind: InboxIntegrationFailure, TaskID: task.ID,
							Message: "Concurrent notice", Provenance: Provenance{Source: SourceUnknown, Author: "fixture"}})
						created <- err
					}()
					<-reached
				}
				if strings.HasPrefix(scenario, "inbox explicit") {
					status := StatusQueued
					if scenario == "inbox explicit complete" {
						status = StatusComplete
					}
					_, err := local.UpdateCard(view, task.ID, claim.TaskRevision+1, CardUpdate{Phase: "intake", Status: status, Actor: "operator"}, false)
					require(t, err)
				}
				if scenario == "inbox label edit" {
					_, err := local.UpdateTask(owner, task.ID, claim.TaskRevision+1, TaskDraft{Title: task.Title, Labels: []string{"reviewed"}})
					require(t, err)
				}
				_, err = local.FinishHarnessExecution(launch, completion)
				require(t, err)
				if inboxRace {
					resume <- struct{}{}
					createErr := <-created
					close(resume)
					resume = nil
					if strings.HasPrefix(scenario, "inbox explicit") || scenario == "inbox label edit" {
						assertError(t, createErr, ErrConflict)
						if scenario == "inbox label edit" {
							scheduled, err := local.GetTask(owner, task.ID)
							require(t, err)
							assertEqual(t, scheduled.Status, StatusQueued)
							assertEqual(t, scheduled.Retry.Attempt, 1)
							assertEqual(t, scheduled.Labels, []string{"reviewed"})
						}
						return
					}
					require(t, createErr)
				}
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
					case "skill failure with destination", "terminal harness failure":
						want = StatusRunning
					}
					assertEqual(t, current.Status, want)
					assertEqual(t, len(entries.Items), 0)
					return
				}
				if attempt == total || scenario == "disabled" || scenario == "uncertain" || scenario == "canceled" {
					assertEqual(t, current.Status, StatusFailed)
					wantEntries := 1
					if inboxRace {
						wantEntries++
					}
					assertEqual(t, len(entries.Items), wantEntries)
					assertEqual(t, current.Retry, AutopilotRetry{})
					if scenario == "uncertain" {
						active, err := local.Reservations(config.Config{}).ActiveForTask(owner, task.ID)
						require(t, err)
						assertEqual(t, active.ID, claim.ID)
					}
					if attempt == total && !slices.ContainsFunc(entries.Items, func(entry InboxEntry) bool {
						return strings.Contains(entry.Message, fmt.Sprintf("%d runs", total))
					}) {
						t.Fatalf("missing run count: %+v", entries.Items)
					}
					return
				}
				if current.Status != StatusQueued {
					t.Fatalf("attempt %d left card %s, want queued", attempt, current.Status)
				}
				if inboxRace || scenario == "harness failure" || scenario == "timeout" {
					return
				}
				assertEqual(t, len(entries.Items), 0)
				assertEqual(t, current.Retry.Attempt, attempt)
				if scenario == "content edit" && attempt == 2 {
					assertEqual(t, current.Title, "Edited running card")
					return
				}
				if scenario == "explicit" {
					_, err := local.CreateFlowTask(view, NewTask{Title: "Unrelated queued card"})
					require(t, err)
					explicit, selected, err := local.ReserveScriptRun(view, "intake", task.ID)
					require(t, err)
					assertEqual(t, selected.Retry, AutopilotRetry{})
					assertEqual(t, explicit.TaskRevision, selected.Revision)
					persisted, err := local.GetTask(owner, task.ID)
					require(t, err)
					assertEqual(t, persisted.Retry, AutopilotRetry{})
					run, bundle := readyHarnessRun(t, local, explicit)
					_, launch, err := local.RecordHarnessLaunch(owner, run.ID, run.Revision, bundle.Revision, "codex", nil)
					require(t, err)
					_, err = local.FinishHarnessExecution(launch, completion)
					require(t, err)
					persisted, err = local.GetTask(owner, task.ID)
					require(t, err)
					assertEqual(t, persisted.Status, StatusFailed)
					assertEqual(t, persisted.Retry, AutopilotRetry{})
					return
				}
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
				if scenario == "maximum" {
					delay = time.Hour
				}
				delay = min(delay<<uint(attempt-1), 24*time.Hour)
				now = now.Add(delay - time.Nanosecond)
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
	corrupt(flowNamespace, string(owner))
	assertError(t, local.ReconcileAutopilotPrerequisites(t.Context(), view), store.ErrCorrupt)
	remove(flowNamespace, string(owner))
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
	require(t, local.ReconcileAutopilotPrerequisites(t.Context(), view))
	_, err = local.EnableProjectExecution(owner, state.Revision, "operator")
	require(t, err)
	assertError(t, local.ReconcileAutopilotPrerequisites(t.Context(), view), store.ErrCorrupt)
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
	found, err := local.HasDaemonPrerequisiteBlocks(owner)
	require(t, err)
	assertEqual(t, found, true)
}

func TestPrerequisiteCorrection(t *testing.T) {
	for _, scenario := range []string{"status cycling", "content edit", "orphan", "paused orphan", "unaccepted", "accepted definition", "corrupt peer"} {
		t.Run(scenario, func(t *testing.T) {
			local, db := backendFixture(t)
			owner := projectID(59)
			enableReservations(t, local, owner)
			view := FlowView{ProjectID: owner, Source: "user", Definition: flow.Definition{Done: "ship", Phases: []flow.Phase{
				{Name: "intake", Skills: map[string]string{"inspect": "SKILL.md"}, Autopilot: &flow.Autopilot{Skill: "inspect", Harness: "codex"}},
				{Name: "ship"},
			}}}
			card, err := local.CreateFlowTask(view, NewTask{Title: "Dependent"})
			require(t, err)
			prerequisite, err := local.CreateFlowTask(view, NewTask{Title: "Prerequisite", Phase: "ship"})
			require(t, err)
			require(t, local.AddDependency(owner, card.ID, prerequisite.ID))
			reconcile := func() error { return local.ReconcileAutopilotPrerequisites(t.Context(), view) }
			readOnly := func() {
				t.Helper()
				held, release := make(chan struct{}), make(chan struct{})
				finished := make(chan error, 1)
				go func() {
					finished <- db.WriteFromView(func(store.RecordView) ([]store.Change, []store.NewEvent, error) {
						close(held)
						<-release
						return nil, nil, nil
					})
				}()
				<-held
				ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
				defer cancel()
				done := make(chan error, 1)
				go func() {
					done <- local.ReconcileAutopilotPrerequisites(ctx, view)
				}()
				var err error
				select {
				case err = <-done:
				case <-ctx.Done():
					err = ctx.Err()
				}
				close(release)
				require(t, <-finished)
				require(t, err)
			}
			read := func() Task {
				task, err := local.GetTask(owner, card.ID)
				require(t, err)
				return task
			}
			if scenario == "unaccepted" {
				view.Repository = &flow.Manifest{Definition: view.Definition}
				readOnly()
				assertEqual(t, read().Revision, card.Revision)
				witness, err := db.Get(dependencyPlacementNamespace, dependencyPlacementBackfilled)
				require(t, err)
				assertEqual(t, len(witness), 0)
				return
			}
			if scenario == "corrupt peer" {
				require(t, db.Write([]store.Change{{Namespace: taskNamespace(owner), Key: strings.Repeat("0", 31) + "1", Value: []byte("corrupt")}}, []store.NewEvent{{Namespace: "fixture"}}))
				if err := reconcile(); !errors.Is(err, store.ErrCorrupt) {
					t.Fatalf("wanted corrupt peer diagnostic, got %v", err)
				}
				assertEqual(t, read().Status, StatusBlocked)
				return
			}
			require(t, reconcile())
			blocked := read()
			switch scenario {
			case "status cycling":
				for _, status := range []Status{StatusRunning, StatusQueued, StatusFailed} {
					moved, err := local.UpdateCard(view, prerequisite.ID, prerequisite.Revision, CardUpdate{Phase: "ship", Status: status, Actor: "fixture"}, false)
					require(t, err)
					prerequisite = moved.Task
					require(t, reconcile())
					assertEqual(t, read().Revision, blocked.Revision)
					snapshot, err := local.OverviewWithFlow(t.Context(), OverviewRequest{ProjectID: owner, Phase: "intake"}, view.Definition)
					require(t, err)
					assertEqual(t, snapshot.Cards[0].PrerequisiteWait, fmt.Sprintf("%.8s · %s", prerequisite.ID, status))
				}
				_, err = local.UpdateCard(view, card.ID, blocked.Revision, CardUpdate{Phase: "ship", Status: StatusQueued, Actor: "fixture"}, false)
				require(t, err)
			case "content edit":
				edited, err := local.UpdateTask(owner, card.ID, blocked.Revision, TaskDraft{Title: "Edited blocked card"})
				require(t, err)
				assertEqual(t, edited.PrerequisiteWait, blocked.PrerequisiteWait)
				_, err = local.UpdateCard(view, prerequisite.ID, prerequisite.Revision, CardUpdate{Phase: "ship", Status: StatusComplete, Actor: "fixture"}, false)
				require(t, err)
				require(t, reconcile())
				assertEqual(t, read().Status, StatusQueued)
			case "orphan", "paused orphan":
				view.Definition.Phases[0].Autopilot = nil
				if scenario == "paused orphan" {
					_, err := local.PauseProjectExecution(owner, 1, "fixture")
					require(t, err)
					readOnly()
					view.ExecutionPaused = true
					readOnly()
					view.ExecutionPaused = false
					assertEqual(t, read().Revision, blocked.Revision)
					_, err = local.EnableProjectExecution(owner, 2, "fixture")
					require(t, err)
				}
				require(t, reconcile())
				assertEqual(t, read().Status, StatusQueued)
				assertEqual(t, read().PrerequisiteWait, "")
			case "accepted definition":
				// Acceptance takes precedence over the user-supplied phase ordering and autopilot.
				dir := t.TempDir()
				require(t, os.Mkdir(filepath.Join(dir, "inspect"), 0700))
				require(t, os.WriteFile(filepath.Join(dir, "inspect", "SKILL.md"), []byte("Fixture skill"), 0600))
				require(t, os.WriteFile(filepath.Join(dir, flow.RepositoryFile), []byte(`{"done":"ship","phases":[{"name":"intake","skills":{"inspect":"inspect/SKILL.md"},"autopilot":{"skill":"inspect","harness":"codex"}},{"name":"ship"}]}`), 0600))
				accepted, err := flow.ReadRepository(dir)
				require(t, err)
				view.Repository = accepted
				view, err = local.ReviewFlow(view, accepted, accepted.Digest)
				require(t, err)
				view.Definition = flow.Definition{Done: "intake", Phases: []flow.Phase{{Name: "intake"}, {Name: "ship"}}}
				require(t, reconcile())
				assertEqual(t, read().Revision, blocked.Revision)
				view, err = local.CurrentFlow(view)
				require(t, err)
				require(t, os.WriteFile(filepath.Join(dir, flow.RepositoryFile), []byte(`{"done":"ship","phases":[{"name":"intake"},{"name":"ship"}]}`), 0600))
				observed, err := flow.ReadRepository(dir)
				require(t, err)
				view.Repository = observed
				view, err = local.ReviewFlow(view, observed, "")
				require(t, err)
				readOnly()
				assertEqual(t, read().Revision, blocked.Revision)
				// A missing observation pauses every accepted phase.
				view, err = local.ReviewFlow(view, nil, "")
				require(t, err)
				readOnly()
				view, err = local.ReviewFlow(view, observed, observed.Digest)
				require(t, err)
				require(t, reconcile())
				assertEqual(t, read().Status, StatusQueued)
			}
		})
	}
}

func TestPrerequisiteScanReturnsInvalidNamespace(t *testing.T) {
	local, _ := backendFixture(t)
	view := FlowView{ProjectID: project.ID(strings.Repeat("a", 32766)), Definition: flow.Default()}
	assertError(t, local.ReconcileAutopilotPrerequisites(t.Context(), view), store.ErrInvalid)
	_, err := local.HasDaemonPrerequisiteBlocks(view.ProjectID)
	assertError(t, err, store.ErrInvalid)
}

func TestExplicitRunClaimCannotLoseRetryOnConflict(t *testing.T) {
	local, db := backendFixture(t)
	owner := projectID(59)
	enableReservations(t, local, owner)
	view, err := local.ObserveAutopilots(t.Context(), FlowView{ProjectID: owner, Source: "user",
		Definition: flow.Definition{Done: "intake", Phases: []flow.Phase{
			{Name: "intake", Skills: map[string]string{"inspect": "SKILL.md"}, Autopilot: &flow.Autopilot{
				Skill: "inspect", Harness: "codex", Default: "on", Script: "./fixture",
			}},
		}}}, "", 0)
	require(t, err)
	task, err := local.CreateFlowTask(view, NewTask{Title: "Pending retry"})
	require(t, err)
	task.Retry = AutopilotRetry{Attempt: 1, Limit: 5, NotBefore: fixtureTime.Add(time.Minute)}
	write := func() {
		change, _ := deliveryWrite(taskNamespace(owner), string(task.ID), task)
		require(t, db.Write([]store.Change{change}, []store.NewEvent{{Namespace: "fixture"}}))
	}
	write()
	require(t, local.ensureDependencyPlacements())
	reached, resume, result := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	defer close(resume)
	racing := NewLocal(db, func() time.Time {
		close(reached)
		<-resume
		return fixtureTime
	})
	go func() {
		_, _, err := racing.ReserveScriptRun(view, "intake", task.ID)
		result <- err
	}()
	<-reached
	updated, err := local.UpdateTask(owner, task.ID, task.Revision, TaskDraft{Title: "Concurrent edit"})
	require(t, err)
	resume <- struct{}{}
	assertError(t, <-result, ErrConflict)
	_, err = local.Reservations(config.Config{}).ActiveForTask(owner, task.ID)
	assertError(t, err, ErrNotFound)
	task, err = local.GetTask(owner, task.ID)
	require(t, err)
	assertEqual(t, task.Retry, updated.Retry)
	assertEqual(t, task.Revision, updated.Revision)
	task.Revision = ^uint64(0)
	write()
	_, _, err = local.ReserveScriptRun(view, "intake", task.ID)
	assertError(t, err, ErrConflict)
}

func TestPrerequisiteProjectionAndWriteFaults(t *testing.T) {
	local, db := backendFixture(t)
	owner := projectID(59)
	enableReservations(t, local, owner)
	view := FlowView{ProjectID: owner, Source: "user", Definition: flow.Definition{Done: "ship", Phases: []flow.Phase{
		{Name: "intake", Skills: map[string]string{"inspect": "SKILL.md"}, Autopilot: &flow.Autopilot{Skill: "inspect", Harness: "codex"}},
		{Name: "ship"},
	}}}
	card, err := local.CreateFlowTask(view, NewTask{Title: "Dependent"})
	require(t, err)
	parent, err := local.CreateFlowTask(view, NewTask{Title: "Prerequisite", Phase: "ship"})
	require(t, err)
	require(t, local.AddDependency(owner, card.ID, parent.ID))
	write := func(namespace, key string, data []byte) {
		t.Helper()
		require(t, db.Write([]store.Change{{Namespace: namespace, Key: key, Value: data, Delete: data == nil}},
			[]store.NewEvent{{Namespace: "fixture"}}))
	}
	// A damaged split publication cannot enqueue a mutation.
	write(splitNamespace(owner), string(card.ID), []byte("bad"))
	assertError(t, local.ReconcileAutopilotPrerequisites(t.Context(), view), store.ErrCorrupt)
	write(splitNamespace(owner), string(card.ID), nil)
	canceled, cancel := context.WithCancel(t.Context())
	defer cancel()
	interrupted := NewLocal(db, func() time.Time {
		cancel()
		return fixtureTime
	})
	assertError(t, interrupted.ReconcileAutopilotPrerequisites(canceled, view), context.Canceled)
	require(t, local.ReconcileAutopilotPrerequisites(t.Context(), view))
	board := func() error {
		_, err := local.OverviewWithFlow(t.Context(), OverviewRequest{ProjectID: owner, Phase: "intake"}, view.Definition)
		return err
	}
	write(taskNamespace(owner), string(parent.ID), nil)
	assertError(t, board(), ErrNotFound)
	write(relationshipNamespace, string(owner), []byte("bad"))
	assertError(t, board(), store.ErrCorrupt)
	write(taskNamespace(owner), strings.Repeat("0", 32), []byte("bad"))
	write(taskNamespace(owner), strings.Repeat("f", 32), []byte("bad"))
	found, err := local.HasDaemonPrerequisiteBlocks(owner)
	require(t, err)
	assertEqual(t, found, true)
	write(taskNamespace(owner), string(card.ID), nil)
	_, err = local.HasDaemonPrerequisiteBlocks(owner)
	assertError(t, err, store.ErrCorrupt)
}
