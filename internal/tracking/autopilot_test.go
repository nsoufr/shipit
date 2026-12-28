package tracking

import (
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

func TestAutopilotSelectionAndRestart(t *testing.T) {
	_, db := backendFixture(t)
	now := fixtureTime
	local := NewLocal(db, func() time.Time { return now })
	owner := projectID(55)
	enableReservations(t, local, owner)
	limit := 2
	phase := flow.Phase{Name: "intake", Skills: map[string]string{"inspect": "SKILL.md"}, Autopilot: &flow.Autopilot{
		Skill: "inspect", Harness: "codex", Default: "on", Concurrency: &limit,
	}}
	def := flow.Definition{Phases: []flow.Phase{phase, {Name: "done"}}, Done: "done"}
	view, err := local.ObserveAutopilots(t.Context(), FlowView{ProjectID: owner, Source: "user", Definition: def}, "", 0)
	require(t, err)
	assertEqual(t, view.AutopilotLabel("intake"), "on")
	assertEqual(t, view.AutopilotLabel("done"), "")

	add := func(title string, priority Priority) Task {
		t.Helper()
		task, err := local.CreateFlowTask(view, NewTask{Title: title, Priority: priority})
		require(t, err)
		now = now.Add(time.Second)
		return task
	}
	blocked := add("Top priority, dependency pending", P1)
	earliest := add("Old high priority", P2)
	latest := add("New high priority", P2)
	prerequisite := add("Dependency", P3)
	require(t, local.AddDependency(owner, blocked.ID, prerequisite.ID))

	selectCard := func(expected Task) Reservation {
		t.Helper()
		claim, task, err := local.SelectAutopilot(view, phase.Name)
		require(t, err)
		assertEqual(t, task.ID, expected.ID)
		assertEqual(t, claim.TaskID, expected.ID)
		return claim
	}
	first, second := selectCard(earliest), selectCard(latest)
	_, _, err = local.SelectAutopilot(view, phase.Name)
	assertError(t, err, ErrReservationCapacity)
	run, err := local.BindRun(owner, first.ID, first.Revision)
	require(t, err)
	_, _, err = local.RecordLaunchIntent(owner, run.ID, 1, nil)
	assertError(t, err, ErrConflict)
	path := filepath.Join(t.TempDir(), "restart.db")
	require(t, db.Backup(path))
	restarted := openFixture(t, path)
	local = NewLocal(restarted, func() time.Time { return now })
	require(t, local.RecoverInterruptedExecutions(t.Context()))
	ledger := local.Reservations(config.Config{})
	for _, claim := range []Reservation{first, second} {
		got, err := local.GetRecoveryReceipt(owner, claim.ID)
		require(t, err)
		assertEqual(t, got.Disposition, RecoveryNoLaunch)
	}
	first = selectCard(earliest)
	if first.ID == run.ClaimID {
		t.Fatal("recovery reused a pre-restart claim")
	}
	_, err = local.UpdateCard(view, prerequisite.ID, prerequisite.Revision, CardUpdate{Phase: "done", Status: StatusComplete, Actor: "fixture"}, false)
	require(t, err)
	second = selectCard(blocked)
	_, err = ledger.Release(owner, second.ID, second.Revision, "fixture")
	require(t, err)
	updated, err := local.ObserveAutopilots(t.Context(), view, "intake", view.Autopilots["intake"].Revision)
	require(t, err)
	assertEqual(t, updated.AutopilotLabel("intake"), "off")
	_, err = local.ObserveAutopilots(t.Context(), view, "intake", view.Autopilots["intake"].Revision)
	assertError(t, err, ErrConflict)
	_, _, err = local.SelectAutopilot(view, phase.Name)
	assertError(t, err, ErrConflict)
	_, _, err = local.SelectAutopilot(updated, phase.Name)
	assertError(t, err, ErrConflict)
}

func TestAutopilotReleaseRechecksClaimAfterCompetingReplacement(t *testing.T) {
	local, db := backendFixture(t)
	owner := projectID(55)
	enableReservations(t, local, owner)
	phase := flow.Phase{Name: "intake", Skills: map[string]string{"inspect": "SKILL.md"}, Autopilot: &flow.Autopilot{
		Skill: "inspect", Harness: "codex", Default: "on",
	}}
	view, err := local.ObserveAutopilots(t.Context(), FlowView{ProjectID: owner, Source: "user", Definition: flow.Definition{
		Phases: []flow.Phase{phase}, Done: phase.Name,
	}}, "", 0)
	require(t, err)
	task, err := local.CreateFlowTask(view, NewTask{Title: "Queued fixture"})
	require(t, err)
	claim, _, err := local.SelectAutopilot(view, phase.Name)
	require(t, err)
	_, err = local.BindRun(owner, claim.ID, claim.Revision)
	require(t, err)
	ledger := local.Reservations(config.Config{})
	var released, replacement Reservation
	competing := NewLocal(db, func() time.Time {
		if replacement.ID != "" {
			t.Fatal("retried a superseded release")
		}
		var err error
		released, err = ledger.Release(owner, claim.ID, claim.Revision, "operator")
		require(t, err)
		replacement, _, err = local.SelectAutopilot(view, phase.Name)
		require(t, err)
		return fixtureTime
	}).Reservations(config.Config{})
	result, err := competing.Release(owner, claim.ID, claim.Revision, "Shipit autopilot")
	assertError(t, err, ErrConflict)
	assertEqual(t, result, Reservation{})
	active, err := ledger.ActiveForTask(owner, task.ID)
	require(t, err)
	if active != replacement || active.ID == claim.ID {
		t.Fatalf("superseded release changed replacement claim: %+v", active)
	}
	replayed, err := ledger.Release(owner, claim.ID, released.Revision, "operator")
	require(t, err)
	assertEqual(t, replayed, released)
}

func TestAutopilotMigratedProjectDefaultsOff(t *testing.T) {
	local, db := backendFixture(t)
	owner := projectID(56)
	p := createProject(t, local, owner)
	raw, err := json.Marshal(p)
	require(t, err)
	require(t, db.Write([]store.Change{{Namespace: projectNamespace, Key: string(owner), Value: raw}}, []store.NewEvent{{Namespace: "fixture"}}))
	phase := flow.Phase{Name: "backlog", Skills: map[string]string{"inspect": "SKILL.md"}, Autopilot: &flow.Autopilot{
		Skill: "inspect", Harness: "codex", Default: "on",
	}}
	view := FlowView{ProjectID: owner, Source: "user", Definition: flow.Definition{Phases: []flow.Phase{phase}, Done: "backlog"}}
	observed, err := local.ObserveAutopilots(t.Context(), view, "", 0)
	require(t, err)
	assertEqual(t, observed.AutopilotLabel(PhaseBacklog), "off")
	_, err = local.ObserveAutopilots(t.Context(), view, "ship", 1)
	assertError(t, err, ErrInvalid)
}

func TestAutopilotFailsClosedOnDamagedSchedulingRecords(t *testing.T) {
	for _, name := range []string{"state", "flow", "control", "head", "membership", "relationships", "delivery", "task", "split publication", "run session", "dependency", "dependency index"} {
		t.Run(name, func(t *testing.T) {
			local, db := backendFixture(t)
			owner := projectID(57)
			enableReservations(t, local, owner)
			phase := flow.Phase{Name: "intake", Skills: map[string]string{"inspect": "SKILL.md"}, Autopilot: &flow.Autopilot{
				Skill: "inspect", Harness: "claude-code", Default: "on",
			}}
			view := FlowView{ProjectID: owner, Source: "user", Definition: flow.Definition{Phases: []flow.Phase{phase}, Done: "intake"}}
			view, err := local.ObserveAutopilots(t.Context(), view, "", 0)
			require(t, err)
			task, err := local.CreateFlowTask(view, NewTask{Title: "Queued fixture"})
			require(t, err)
			var patch store.Change
			switch name {
			case "state":
				patch = store.Change{Namespace: autopilotNamespace, Key: autopilotKey(owner, phase.Name), Value: []byte(`{"revision":0}`)}
			case "flow":
				patch = store.Change{Namespace: flowNamespace, Key: string(owner), Value: []byte("broken")}
			case "control":
				patch = store.Change{Namespace: executionNamespace, Key: string(owner), Value: []byte("broken")}
			case "head":
				patch = store.Change{Namespace: reservationHeadNamespace, Key: reservationHeadKey, Value: []byte("broken")}
			case "membership":
				claim, _, err := local.SelectAutopilot(view, phase.Name)
				require(t, err)
				patch = store.Change{Namespace: reservationNamespace(owner), Key: string(claim.ID), Value: []byte("broken")}
			case "relationships":
				patch = store.Change{Namespace: relationshipNamespace, Key: string(owner), Value: []byte("broken")}
			case "delivery":
				patch = store.Change{Namespace: "deployment.active", Key: string(owner), Value: []byte("broken")}
			case "task":
				patch = store.Change{Namespace: taskNamespace(owner), Key: string(task.ID), Value: []byte("broken")}
			case "split publication":
				patch = store.Change{Namespace: splitNamespace(owner), Key: string(task.ID), Value: []byte("broken")}
			case "run session":
				patch = store.Change{Namespace: dispatchSessionRun, Key: reservationActiveKey(owner, task.ID), Value: []byte("broken")}
			case "dependency index":
				patch = store.Change{Namespace: dependencyPlacementNamespace, Key: dependencyPlacementBackfilled, Value: []byte("broken")}
			case "dependency":
				parent, err := local.CreateFlowTask(view, NewTask{Title: "Prerequisite"})
				require(t, err)
				require(t, local.AddDependency(owner, task.ID, parent.ID))
				patch = store.Change{Namespace: taskNamespace(owner), Key: string(parent.ID), Delete: true}
			}
			require(t, db.Write([]store.Change{patch}, []store.NewEvent{{Namespace: "fixture"}}))
			switch name {
			case "state", "flow":
				_, err = local.ObserveAutopilots(t.Context(), view, "", 0)
				assertError(t, err, store.ErrCorrupt)
			}
			claim, _, err := local.SelectAutopilot(view, phase.Name)
			if name == "delivery" {
				require(t, err)
				assertEqual(t, claim.TaskID, task.ID)
				return
			}
			if err == nil || claim.ID != "" {
				t.Fatalf("corrupt %s admitted a run: %+v (%v)", name, claim, err)
			}
		})
	}
}

func TestAutopilotScansPastFirstPage(t *testing.T) {
	local, db := backendFixture(t)
	owner := projectID(58)
	enableReservations(t, local, owner)
	phase := flow.Phase{Name: "intake", Skills: map[string]string{"inspect": "SKILL.md"}, Autopilot: &flow.Autopilot{
		Skill: "inspect", Harness: "codex", Default: "on",
	}}
	view, err := local.ObserveAutopilots(t.Context(), FlowView{ProjectID: owner, Source: "user", Definition: flow.Definition{
		Phases: []flow.Phase{phase}, Done: "intake",
	}}, "", 0)
	require(t, err)
	var rows []store.Change
	for i := 1; i <= MaxPageSize+1; i++ {
		task := Task{ID: TaskID(fmt.Sprintf("%032x", i)), ProjectID: owner, Title: "Queued fixture", FlowCard: true,
			Priority: P4, Revision: 1, Phase: "intake", Status: StatusQueued, CreatedAt: fixtureTime, UpdatedAt: fixtureTime}
		if i > MaxPageSize {
			task.Priority = P1
		}
		change, _ := recordWrite(taskNamespace(owner), string(task.ID), task)
		rows = append(rows, change)
	}
	require(t, db.Write(rows, []store.NewEvent{{Namespace: "fixture"}}))
	_, chosen, err := local.SelectAutopilot(view, phase.Name)
	require(t, err)
	assertEqual(t, chosen.ID, TaskID(rows[len(rows)-1].Key))
}

func TestAutopilotPlacementHoldAndMissingProject(t *testing.T) {
	local, db := backendFixture(t)
	owner := projectID(59)
	phase := flow.Phase{Name: "intake", Skills: map[string]string{"inspect": "SKILL.md"}, Autopilot: &flow.Autopilot{
		Skill: "inspect", Harness: "codex", Default: "on",
	}}
	view := FlowView{ProjectID: owner, Source: "user", Definition: flow.Definition{Phases: []flow.Phase{phase}, Done: "intake"}}
	_, err := local.ObserveAutopilots(t.Context(), view, "", 0)
	assertError(t, err, ErrNotFound)
	enableReservations(t, local, owner)
	view, err = local.ObserveAutopilots(t.Context(), view, "", 0)
	require(t, err)
	task, err := local.CreateFlowTask(view, NewTask{Title: "Placement held"})
	require(t, err)
	require(t, db.Write([]store.Change{{Namespace: TodoistPlacementHoldNamespace, Key: string(task.ID), Value: []byte("hold")}},
		[]store.NewEvent{{Namespace: "fixture"}}))
	claim, _, err := local.SelectAutopilot(view, phase.Name)
	require(t, err)
	assertEqual(t, claim, Reservation{})
}

func TestAutopilotRejectsExhaustedClaimGeneration(t *testing.T) {
	local, db := backendFixture(t)
	owner := projectID(60)
	enableReservations(t, local, owner)
	phase := flow.Phase{Name: "intake", Skills: map[string]string{"inspect": "SKILL.md"}, Autopilot: &flow.Autopilot{
		Skill: "inspect", Harness: "codex", Default: "on",
	}}
	view, err := local.ObserveAutopilots(t.Context(), FlowView{ProjectID: owner, Source: "user", Definition: flow.Definition{
		Phases: []flow.Phase{phase}, Done: "intake"}}, "", 0)
	require(t, err)
	_, err = local.CreateFlowTask(view, NewTask{Title: "Needs a new claim"})
	require(t, err)
	change, audit := recordWrite(reservationHeadNamespace, reservationHeadKey, reservationHead{Generation: ^uint64(0), Active: 1, UpdatedAt: fixtureTime})
	require(t, db.Write([]store.Change{change, {Namespace: reservationHeadNamespace, Key: reservationFormatKey, Value: []byte(reservationFormat)}}, []store.NewEvent{audit}))
	claim, _, err := local.SelectAutopilot(view, phase.Name)
	assertError(t, err, ErrConflict)
	assertEqual(t, claim, Reservation{})
}

func TestAutopilotRunRejectsDriftedBindings(t *testing.T) {
	local, db := backendFixture(t)
	owner := projectID(61)
	enableReservations(t, local, owner)
	const phase = "main"
	view, err := local.ObserveAutopilots(t.Context(), FlowView{ProjectID: owner, Source: "user", Definition: flow.Definition{
		Done: phase, Phases: []flow.Phase{{Name: phase, Skills: map[string]string{"inspect": "SKILL.md"},
			Autopilot: &flow.Autopilot{Skill: "inspect", Harness: "claude-code", Default: "on"}}},
	}}, "", 0)
	require(t, err)
	task, err := local.CreateFlowTask(view, NewTask{Title: "Original card"})
	require(t, err)
	claim, _, err := local.SelectAutopilot(view, phase)
	require(t, err)
	run, err := local.BindRun(owner, claim.ID, claim.Revision)
	require(t, err)
	assertEqual(t, claim.Autopilot.adapter(), "claude")
	for _, damaged := range []Run{
		func() Run { copy := run; copy.Skill = "different"; return copy }(),
		func() Run { copy := run; copy.Phase = "different"; return copy }(),
	} {
		change, event := recordWrite(runNamespace(owner), string(run.ID), runRecord{Kind: damaged.State, Run: damaged})
		require(t, db.Write([]store.Change{change}, []store.NewEvent{event}))
		_, err = local.GetRun(owner, run.ID)
		assertError(t, err, store.ErrCorrupt)
		_, err = local.UpdateCard(view, task.ID, task.Revision, CardUpdate{Actor: "fixture", RunID: run.ID,
			Status: StatusComplete, Summary: "Damaged identity must be refused."}, true)
		assertError(t, err, store.ErrCorrupt)
	}
}

func TestCorrectionDependencyAfterDone(t *testing.T) {
	for _, scenario := range []struct {
		name       string
		placements []CardUpdate
		ready      bool
	}{
		{"ship queued", []CardUpdate{{Phase: "ship", Status: StatusQueued}}, false},
		{"ship waiting", []CardUpdate{{Phase: "ship", Status: StatusWaitingForUser}}, false},
		{"ship complete", []CardUpdate{{Phase: "ship", Status: StatusComplete}}, true},
		{"ship queued then complete", []CardUpdate{{Phase: "ship", Status: StatusQueued}, {Phase: "ship", Status: StatusComplete}}, true},
		{"ship waiting then complete", []CardUpdate{{Phase: "ship", Status: StatusWaitingForUser}, {Phase: "ship", Status: StatusComplete}}, true},
		{"ship complete then tad queued", []CardUpdate{{Phase: "ship", Status: StatusComplete}, {Phase: "tad", Status: StatusQueued}}, true},
		{"ship waiting then tad queued", []CardUpdate{{Phase: "ship", Status: StatusWaitingForUser}, {Phase: "tad", Status: StatusQueued}}, true},
		{"tad queued directly", []CardUpdate{{Phase: "tad", Status: StatusQueued}}, true},
		{"ship complete then reopened", []CardUpdate{{Phase: "ship", Status: StatusComplete}, {Phase: "ship", Status: StatusWaitingForUser}}, true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			local, _ := backendFixture(t)
			owner := projectID(55)
			enableReservations(t, local, owner)
			def := flow.Definition{Phases: []flow.Phase{
				{Name: "intake", Skills: map[string]string{"inspect": "SKILL.md"}, Autopilot: &flow.Autopilot{Skill: "inspect", Harness: "codex", Default: "on"}},
				{Name: "ship"}, {Name: "tad"},
			}, Done: "ship"}
			view, err := local.ObserveAutopilots(t.Context(), FlowView{ProjectID: owner, Source: "user", Definition: def}, "", 0)
			require(t, err)
			task, err := local.CreateFlowTask(view, NewTask{Title: "Dependent"})
			require(t, err)
			dependency, err := local.CreateFlowTask(view, NewTask{Title: "Prerequisite"})
			require(t, err)
			require(t, local.AddDependency(owner, task.ID, dependency.ID))
			for _, placement := range scenario.placements {
				placement.Actor = "fixture"
				report, err := local.UpdateCard(view, dependency.ID, dependency.Revision, placement, false)
				require(t, err)
				dependency = report.Task
			}
			claim, _, err := local.SelectAutopilot(view, "intake")
			require(t, err)
			var expected TaskID
			if scenario.ready {
				expected = task.ID
			}
			assertEqual(t, claim.TaskID, expected)
		})
	}
}

func TestCorrectionDefaultOnlyAtCreation(t *testing.T) {
	local, _ := backendFixture(t)
	owner := projectID(55)
	a := &flow.Autopilot{Skill: "inspect", Harness: "codex", Default: "on"}
	def := flow.Definition{Phases: []flow.Phase{{Name: "first", Skills: map[string]string{"inspect": "SKILL.md"}, Autopilot: a}}, Done: "first"}
	_, err := local.CreateProjectWithFlow(owner, ProjectDraft{Name: "Configured on creation"}, def)
	require(t, err)
	_, err = local.EnableProjectExecution(owner, 0, "fixture")
	require(t, err)
	view, err := local.ObserveAutopilots(t.Context(), FlowView{ProjectID: owner, Source: "user", Definition: def}, "", 0)
	require(t, err)
	assertEqual(t, view.AutopilotLabel("first"), "on")
	view.Definition.Phases = append(view.Definition.Phases, flow.Phase{Name: "later", Skills: map[string]string{"inspect": "later/SKILL.md"}, Autopilot: a})
	view, err = local.ObserveAutopilots(t.Context(), view, "", 0)
	require(t, err)
	assertEqual(t, view.AutopilotLabel("later"), "off")
}

func TestCorrectionProjectPausedLabel(t *testing.T) {
	local, _ := backendFixture(t)
	owner := projectID(55)
	createProject(t, local, owner)
	def := flow.Definition{Phases: []flow.Phase{
		{Name: "intake", Skills: map[string]string{"inspect": "SKILL.md"}, Autopilot: &flow.Autopilot{Skill: "inspect", Harness: "codex", Default: "on"}},
	}, Done: "intake"}
	view, err := local.ObserveAutopilots(t.Context(), FlowView{ProjectID: owner, Source: "user", Definition: def}, "", 0)
	require(t, err)
	assertEqual(t, view.AutopilotLabel("intake"), "paused")
}

func TestCorrectionDependencyReadsAuditedHistory(t *testing.T) {
	local, db := backendFixture(t)
	owner := createProject(t, local, projectID(93)).ID
	view := FlowView{ProjectID: owner, Definition: flow.Default()}
	task, err := local.CreateFlowTask(view, NewTask{Title: "Historical prerequisite"})
	require(t, err)
	require(t, db.ReadRecords(func(view store.RecordView) error {
		graph := taskGraph{Dependencies: map[TaskID][]TaskID{task.ID: {taskID(99)}}}
		ready, err := flowCardReady(&eligibilityRecords{view: view}, task, graph, autopilotClaim{Done: PhaseShip}, "")
		assertError(t, err, ErrNotFound)
		assertEqual(t, ready, false)
		return nil
	}))

	events := make([]store.NewEvent, MaxPageSize)
	for i := range events {
		events[i].Namespace = "fixture"
	}
	require(t, db.Write(nil, events))
	_, err = local.UpdateCard(view, task.ID, task.Revision, CardUpdate{Phase: PhaseShip, Status: StatusComplete, Actor: "fixture"}, false)
	require(t, err)
	check := func(done Phase, want bool, wantErr error) {
		t.Helper()
		require(t, db.ReadRecords(func(view store.RecordView) error {
			got, err := enteredDone(view, task, autopilotClaim{Done: done})
			assertError(t, err, wantErr)
			assertEqual(t, got, want)
			return nil
		}))
	}
	completeKey := dependencyPlacementKey(task, PhaseShip, true)
	require(t, db.Write([]store.Change{{Namespace: dependencyPlacementNamespace, Key: completeKey, Delete: true}},
		[]store.NewEvent{{Namespace: "fixture"}}))
	check(PhaseShip, false, nil)
	require(t, local.ensureDependencyPlacements())
	require(t, local.ensureDependencyPlacements())
	require(t, db.MaterializeIndex(dependencyPlacementNamespace, backfillDependencyPlacements))
	check(PhaseShip, true, nil)
	check(PhaseTAD, false, nil)
	require(t, db.Write([]store.Change{{Namespace: dependencyPlacementNamespace, Key: completeKey, Value: []byte("invalid")}},
		[]store.NewEvent{{Namespace: "fixture"}}))
	check(PhaseShip, false, store.ErrCorrupt)
}

func TestCorrectionExistingAutopilotClosesInitialization(t *testing.T) {
	local, db := backendFixture(t)
	owner := createProject(t, local, projectID(93)).ID
	view := FlowView{ProjectID: owner, Definition: flow.Definition{Done: "intake", Phases: []flow.Phase{
		{Name: "intake", Skills: map[string]string{"inspect": "SKILL.md"}, Autopilot: &flow.Autopilot{Skill: "inspect", Harness: "codex", Default: "on"}},
	}}}
	change, event := recordWrite(autopilotNamespace, autopilotKey(owner, "intake"), AutopilotState{Revision: 1})
	require(t, db.Write([]store.Change{change}, []store.NewEvent{event}))
	got, err := local.ObserveAutopilots(t.Context(), view, "", 0)
	require(t, err)
	assertEqual(t, got.AutopilotLabel("intake"), "off")
	corrupt := store.Change{Namespace: executionNamespace, Key: string(owner), Value: []byte("broken")}
	require(t, db.Write([]store.Change{corrupt}, []store.NewEvent{{Namespace: "fixture"}}))
	_, err = local.ObserveAutopilots(t.Context(), view, "", 0)
	assertError(t, err, store.ErrCorrupt)
}

func TestCorrectionDependencyIgnoresUnrelatedHistoryAfterBackfill(t *testing.T) {
	local, db := backendFixture(t)
	owner := projectID(77)
	enableReservations(t, local, owner)
	definition := flow.Definition{Done: "ship", Phases: []flow.Phase{
		{Name: "intake", Skills: map[string]string{"inspect": "SKILL.md"}, Autopilot: &flow.Autopilot{Skill: "inspect", Harness: "codex", Default: "on"}},
		{Name: "ship"}, {Name: "tad"},
	}}
	view, err := local.ObserveAutopilots(t.Context(), FlowView{ProjectID: owner, Source: "user", Definition: definition}, "", 0)
	require(t, err)
	card, err := local.CreateFlowTask(view, NewTask{Title: "Dependent"})
	require(t, err)
	prerequisite, err := local.CreateFlowTask(view, NewTask{Title: "Prerequisite"})
	require(t, err)
	require(t, local.AddDependency(owner, card.ID, prerequisite.ID))
	waiting, err := local.UpdateCard(view, prerequisite.ID, prerequisite.Revision,
		CardUpdate{Phase: "ship", Status: StatusWaitingForUser, Actor: "fixture"}, false)
	require(t, err)
	claim, _, err := local.SelectAutopilot(view, "intake")
	require(t, err)
	assertEqual(t, claim, Reservation{})

	unrelated, err := json.Marshal(AuditEvent{ProjectID: projectID(78), TaskID: taskID(78), Kind: "task.created", Phase: "ship", Status: StatusComplete})
	require(t, err)
	history := make([]store.NewEvent, 20_000)
	for i := range history {
		history[i] = store.NewEvent{Namespace: auditNamespace, Data: unrelated}
	}
	// A scan must decode this sentinel to conclude that a missing witness
	// is absent. An indexed read never reaches the unrelated event data.
	history[len(history)-1].Data = []byte("invalid unrelated audit")
	require(t, db.Write(nil, history))
	claim, _, err = local.SelectAutopilot(view, "intake")
	require(t, err)
	assertEqual(t, claim, Reservation{})
	_, err = local.UpdateCard(view, prerequisite.ID, waiting.Task.Revision,
		CardUpdate{Phase: "ship", Status: StatusComplete, Actor: "fixture"}, false)
	require(t, err)

	path := filepath.Join(t.TempDir(), "dependency-index.db")
	require(t, db.Backup(path))
	restarted := NewLocal(openFixture(t, path), func() time.Time { return fixtureTime })
	claim, _, err = restarted.SelectAutopilot(view, "intake")
	require(t, err)
	assertEqual(t, claim.TaskID, card.ID)
	recorded, err := restarted.Reservations(config.Config{}).ActiveForTask(owner, card.ID)
	require(t, err)
	assertEqual(t, recorded.Autopilot.AfterDone, "tad")
}

func TestCorrectionDependencyWitnessFencesAndFlowChange(t *testing.T) {
	local, db := backendFixture(t)
	owner := projectID(79)
	enableReservations(t, local, owner)
	definition := flow.Definition{Done: "ship", Phases: []flow.Phase{
		{Name: "intake", Skills: map[string]string{"inspect": "SKILL.md"}, Autopilot: &flow.Autopilot{Skill: "inspect", Harness: "codex", Default: "on"}},
		{Name: "ship"}, {Name: "tad"},
	}}
	view, err := local.ObserveAutopilots(t.Context(), FlowView{ProjectID: owner, Source: "user", Definition: definition}, "", 0)
	require(t, err)
	dependent, err := local.CreateFlowTask(view, NewTask{Title: "Dependent"})
	require(t, err)
	later, err := local.CreateFlowTask(view, NewTask{Title: "Created in a later phase", Phase: "tad"})
	require(t, err)
	require(t, local.AddDependency(owner, dependent.ID, later.ID))
	complete, replica, err := local.PrepareTodoistTask(owner, "", 0, TaskDraft{Title: "Audited creation in done with complete status"}, "",
		Task{Phase: "ship", Status: StatusComplete, FlowCard: true})
	require(t, err)
	require(t, replica.Err)
	require(t, db.WriteIf(replica.Conditions, replica.Changes, replica.Events))
	require(t, local.AddDependency(owner, dependent.ID, complete.ID))

	graph, _, err := local.readTaskGraph(owner)
	require(t, err)
	checkReads := func(view store.RecordView) error {
		observed := eligibilityRecords{view: view}
		ready, err := flowCardReady(&observed, dependent, graph, autopilotClaim{Done: "ship", AfterDone: "tad"}, "")
		require(t, err)
		assertEqual(t, ready, true)
		var witnesses int
		for _, lookup := range observed.conditions {
			if lookup.Namespace == dependencyPlacementNamespace {
				witnesses++
			}
		}
		assertEqual(t, witnesses, 3)
		return nil
	}
	require(t, db.ReadRecords(checkReads))

	// Current phase positions govern the same historical witnesses.
	reordered := view
	reordered.Definition.Phases = []flow.Phase{definition.Phases[0], definition.Phases[2], definition.Phases[1]}
	claim, _, err := local.SelectAutopilot(reordered, "intake")
	require(t, err)
	assertEqual(t, claim, Reservation{})
	redefined := view
	redefined.Definition.Done = "tad"
	claim, _, err = local.SelectAutopilot(redefined, "intake")
	require(t, err)
	assertEqual(t, claim, Reservation{})

	// Delete a proof after the coherent snapshot but before the claim write.
	mutated := false
	changing := NewLocal(db, func() time.Time {
		if !mutated {
			mutated = true
			require(t, db.Write([]store.Change{{
				Namespace: dependencyPlacementNamespace, Key: dependencyPlacementKey(later, "tad", false), Delete: true,
			}}, []store.NewEvent{{Namespace: "fixture"}}))
		}
		return fixtureTime
	})
	claim, _, err = changing.SelectAutopilot(view, "intake")
	assertError(t, err, ErrConflict)
	assertEqual(t, claim, Reservation{})
	assertEqual(t, mutated, true)
	_, err = local.Reservations(config.Config{}).ActiveForTask(owner, dependent.ID)
	assertError(t, err, ErrNotFound)
	invalid := view
	invalid.Definition.Done = "absent"
	_, _, err = local.SelectAutopilot(invalid, "intake")
	assertError(t, err, ErrConflict)
	stale := view
	stale.AcceptedDigest = strings.Repeat("a", 64)
	_, _, err = local.SelectAutopilot(stale, "intake")
	assertError(t, err, ErrConflict)
}

func TestCorrectionDependencyBackfillRejectsCorruptHistory(t *testing.T) {
	local, db := backendFixture(t)
	require(t, db.Write(nil, []store.NewEvent{{Namespace: auditNamespace, Data: []byte("invalid")}}))
	assertError(t, local.ensureDependencyPlacements(), store.ErrCorrupt)
	require(t, db.ReadRecords(func(view store.RecordView) error {
		ready, err := readPlacementWitness(view, dependencyPlacementBackfilled)
		require(t, err)
		assertEqual(t, ready, false)
		return nil
	}))
	// A malformed checkpoint must never bypass the audit backfill.
	require(t, db.Write([]store.Change{{Namespace: dependencyPlacementNamespace, Key: dependencyPlacementBackfilled, Value: []byte("invalid")}},
		[]store.NewEvent{{Namespace: "fixture"}}))
	assertError(t, local.ensureDependencyPlacements(), store.ErrCorrupt)
}

func TestCorrectionDependencyLaterPhasesPreserveLegacyClaimShape(t *testing.T) {
	claim := autopilotClaim{Phase: "intake", Done: "ship", Skill: "inspect", Harness: "codex", Revision: 1}
	assertEqual(t, claim.valid(), true)
	for _, invalid := range []string{"ship", "tad/tad", "tad/", "overview", strings.Repeat("tad/", 32)} {
		claim.AfterDone = invalid
		assertEqual(t, claim.valid(), false)
	}
}
