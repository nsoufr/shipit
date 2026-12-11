package tracking

import (
	"encoding/json"
	"fmt"
	"path/filepath"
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
	for _, name := range []string{"state", "flow", "control", "head", "membership", "relationships", "delivery", "task", "native", "dependency"} {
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
			case "native":
				patch = store.Change{Namespace: nativeAudit, Key: reservationActiveKey(owner, task.ID), Value: []byte("broken")}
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
		change, _ := deliveryWrite(taskNamespace(owner), string(task.ID), task)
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
	change, audit := deliveryWrite(reservationHeadNamespace, reservationHeadKey, reservationHead{Generation: ^uint64(0), Active: 1, UpdatedAt: fixtureTime})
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
		change, event := deliveryWrite(runNamespace(owner), string(run.ID), runRecord{Kind: damaged.State, Run: damaged})
		require(t, db.Write([]store.Change{change}, []store.NewEvent{event}))
		_, err = local.GetRun(owner, run.ID)
		assertError(t, err, store.ErrCorrupt)
		_, err = local.UpdateCard(view, task.ID, task.Revision, CardUpdate{Actor: "fixture", RunID: run.ID,
			Status: StatusComplete, Summary: "Damaged identity must be refused."}, true)
		assertError(t, err, store.ErrCorrupt)
	}
}

func TestCorrectionDependencyAfterDone(t *testing.T) {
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
	report, err := local.UpdateCard(view, dependency.ID, dependency.Revision, CardUpdate{Phase: "ship", Status: StatusQueued, Actor: "fixture"}, false)
	require(t, err)
	_, err = local.UpdateCard(view, dependency.ID, report.Task.Revision, CardUpdate{Phase: "tad", Status: StatusQueued, Actor: "fixture"}, false)
	require(t, err)
	claim, _, err := local.SelectAutopilot(view, "intake")
	require(t, err)
	assertEqual(t, claim.TaskID, task.ID)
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
		ready, err := flowCardReady(&eligibilityRecords{view: view}, task, graph, PhaseShip, "")
		assertError(t, err, ErrNotFound)
		assertEqual(t, ready, false)
		return nil
	}))

	events := make([]store.NewEvent, MaxPageSize)
	for i := range events {
		events[i].Namespace = "fixture"
	}
	require(t, db.Write(nil, events))
	_, err = local.UpdateCard(view, task.ID, task.Revision, CardUpdate{Phase: PhaseShip, Status: StatusQueued, Actor: "fixture"}, false)
	require(t, err)
	check := func(done Phase, want bool, wantErr error) {
		t.Helper()
		require(t, db.ReadRecords(func(view store.RecordView) error {
			got, err := enteredDone(view, task, done)
			assertError(t, err, wantErr)
			assertEqual(t, got, want)
			return nil
		}))
	}
	check(PhaseShip, true, nil)
	require(t, db.Write(nil, []store.NewEvent{{Namespace: auditNamespace, Data: []byte("invalid")}}))
	check(PhaseTAD, false, store.ErrCorrupt)
}

func TestCorrectionExistingAutopilotClosesInitialization(t *testing.T) {
	local, db := backendFixture(t)
	owner := createProject(t, local, projectID(93)).ID
	view := FlowView{ProjectID: owner, Definition: flow.Definition{Done: "intake", Phases: []flow.Phase{
		{Name: "intake", Skills: map[string]string{"inspect": "SKILL.md"}, Autopilot: &flow.Autopilot{Skill: "inspect", Harness: "codex", Default: "on"}},
	}}}
	change, event := deliveryWrite(autopilotNamespace, autopilotKey(owner, "intake"), AutopilotState{Revision: 1})
	require(t, db.Write([]store.Change{change}, []store.NewEvent{event}))
	got, err := local.ObserveAutopilots(t.Context(), view, "", 0)
	require(t, err)
	assertEqual(t, got.AutopilotLabel("intake"), "off")
	corrupt := store.Change{Namespace: executionNamespace, Key: string(owner), Value: []byte("broken")}
	require(t, db.Write([]store.Change{corrupt}, []store.NewEvent{{Namespace: "fixture"}}))
	_, err = local.ObserveAutopilots(t.Context(), view, "", 0)
	assertError(t, err, store.ErrCorrupt)
}
