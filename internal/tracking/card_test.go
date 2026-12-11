package tracking

import (
	"encoding/json"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/flow"
	"github.com/contribyard/shipit/internal/store"
)

func TestCardRunOutcomes(t *testing.T) {
	for _, scenario := range []struct {
		name                        string
		report, crash, moved, fails bool
	}{
		{name: "unreported", fails: true},
		{name: "crashed", crash: true, fails: true},
		{name: "reported", report: true},
		{name: "crashed after report", report: true, crash: true, fails: true},
		{name: "operator moved", moved: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			local, db := backendFixture(t)
			owner := createProject(t, local, projectID(1)).ID
			view := FlowView{ProjectID: owner, Definition: flow.Default()}
			task := createTask(t, local, owner)
			run := RunID("run_" + strings.Repeat("a", 32))
			started, err := local.UpdateCard(view, task.ID, task.Revision,
				CardUpdate{Phase: PhaseShaping, Status: StatusRunning, Actor: "operator"}, false)
			require(t, err)
			current := started.Task
			if scenario.report {
				got, err := local.UpdateCard(view, task.ID, current.Revision, CardUpdate{
					Status: StatusComplete, Phase: PhaseTAD, DestinationStatus: StatusQueued,
					Actor: "skill", Summary: "Finished shaping", RunID: run,
				}, true)
				require(t, err)
				current = got.Task
				assertEqual(t, got.Audit.RunID, run)
				assertEqual(t, got.Audit.PreviousStatus, StatusRunning)
				assertEqual(t, got.Audit.Phase, PhaseTAD)
			}
			if scenario.moved {
				got, err := local.UpdateCard(view, task.ID, current.Revision,
					CardUpdate{Phase: PhaseQA, Status: StatusBlocked, Actor: "operator"}, false)
				require(t, err)
				current = got.Task
			}
			require(t, local.FinishCardRun(owner, task.ID, run, started.Task.Revision, scenario.crash))
			reopened := NewLocal(db, local.now)
			require(t, reopened.FinishCardRun(owner, task.ID, run, started.Task.Revision, scenario.crash))
			_, err = reopened.UpdateCard(view, task.ID, current.Revision, CardUpdate{
				Status: StatusComplete, Actor: "skill", Summary: "Late report", RunID: run,
			}, true)
			assertError(t, err, ErrConflict)
			got, err := reopened.GetTask(owner, task.ID)
			require(t, err)
			entries, err := reopened.ListInboxEntries(owner, InboxFilter{}, PageRequest{})
			require(t, err)
			if !scenario.fails {
				assertEqual(t, got, current)
				assertEqual(t, len(entries.Items), 0)
				return
			}
			assertEqual(t, got.Phase, current.Phase)
			assertEqual(t, got.Status, StatusFailed)
			assertEqual(t, got.Revision, current.Revision+1)
			assertEqual(t, len(entries.Items), 1)
			assertEqual(t, entries.Items[0].TaskID, task.ID)
			assertEqual(t, entries.Items[0].Provenance.Reference, string(run))
			events, err := db.Events(0, 100)
			require(t, err)
			last := events[len(events)-1]
			var audit AuditEvent
			require(t, json.Unmarshal(last.Data, &audit))
			assertEqual(t, last.Namespace, auditNamespace)
			assertEqual(t, audit.Kind, "task.run_failed")
			assertEqual(t, audit.PreviousPhase, current.Phase)
			assertEqual(t, audit.PreviousStatus, current.Status)
			assertEqual(t, audit.Phase, got.Phase)
			assertEqual(t, audit.RunID, run)
			assertEqual(t, audit.Summary, entries.Items[0].Message)
		})
	}
}

func TestCardMovePreservesDecisionsAndAllowsTADPlacement(t *testing.T) {
	local, _ := backendFixture(t)
	owner := createProject(t, local, projectID(1)).ID
	view := FlowView{ProjectID: owner, Definition: flow.Default()}
	task := createTask(t, local, owner)
	stopped, decision, err := seedDecision(t, local, task, Stop, PlanVersion{}, "operator")
	require(t, err)
	free, err := local.UpdateCard(view, task.ID, stopped.Revision,
		CardUpdate{Phase: PhaseTAD, Status: StatusComplete, Actor: "operator", Summary: "Skip ahead"}, false)
	require(t, err)
	assertEqual(t, free.Task.Stopped, false)
	assertEqual(t, free.Audit.PreviousStatus, StatusBlocked)
	history, err := local.GetTaskDecision(owner, task.ID, decision.Version)
	require(t, err)
	assertEqual(t, history, decision)
	q := OverviewRequest{ProjectID: owner, Phase: PhaseTAD}
	board, err := local.Overview(t.Context(), q)
	require(t, err)
	assertEqual(t, board.Matches(q), true)
	assertEqual(t, board.PhaseCounts[PhaseTAD], 1)
	assertEqual(t, len(board.Cards), 1)
	assertEqual(t, board.Cards[0].Status, StatusComplete)
}

func TestCardRunRejectsUnusableRecords(t *testing.T) {
	local, db := backendFixture(t)
	owner := createProject(t, local, projectID(1)).ID
	view := FlowView{ProjectID: owner, Definition: flow.Default()}
	task := createTask(t, local, owner)
	run := RunID("run_" + strings.Repeat("b", 32))
	assertError(t, local.FinishCardRun(owner, task.ID, "", task.Revision, true), ErrInvalid)
	assertError(t, local.FinishCardRun(owner, taskID(99), run, task.Revision, true), ErrNotFound)
	ns, key := cardRunNamespace(owner, task.ID), string(run)
	fixtureEvent := []store.NewEvent{{Namespace: "fixture", Data: []byte("{}")}}
	require(t, db.WriteIf(nil, []store.Change{{Namespace: ns, Key: key, Value: []byte("{}")}}, fixtureEvent))
	assertError(t, local.FinishCardRun(owner, task.ID, run, task.Revision, true), store.ErrCorrupt)
	_, err := local.UpdateCard(view, task.ID, task.Revision,
		CardUpdate{Status: StatusComplete, Actor: "skill", Summary: "Corrupt report marker", RunID: run}, true)
	assertError(t, err, store.ErrCorrupt)

	task.Revision = math.MaxUint64
	raw, err := json.Marshal(task)
	require(t, err)
	require(t, db.WriteIf(nil, []store.Change{{Namespace: taskNamespace(owner), Key: string(task.ID), Value: raw}}, fixtureEvent))
	assertError(t, local.FinishCardRun(owner, task.ID, RunID("run_"+strings.Repeat("c", 32)), task.Revision, true), ErrConflict)
}

func TestCardUpdateChecksFlowAndAtomicWrite(t *testing.T) {
	local, db := backendFixture(t)
	owner := createProject(t, local, projectID(1)).ID
	task := createTask(t, local, owner)
	view := FlowView{ProjectID: owner, Source: "user", Definition: flow.Definition{
		Phases: []flow.Phase{{Name: "verify"}}, Done: "verify",
	}}
	_, err := local.UpdateCard(view, task.ID, task.Revision, CardUpdate{}, true)
	assertError(t, err, ErrInvalid)
	_, err = local.UpdateCard(view, task.ID, task.Revision, CardUpdate{Phase: PhaseQA, Status: StatusQueued, Actor: "operator"}, false)
	assertError(t, err, ErrInvalid)
	result, err := local.UpdateCard(view, task.ID, task.Revision, CardUpdate{Status: StatusRunning, Actor: "skill", Summary: "Status only"}, true)
	require(t, err)
	assertEqual(t, result.Task.Phase, task.Phase)
	run := RunID("run_" + strings.Repeat("d", 32))
	assertError(t, local.FinishCardRun(owner, task.ID, run, result.Task.Revision+1, false), ErrConflict)

	before, raw, err := local.readTask(owner, task.ID)
	require(t, err)
	mutation := local.cardMutation(before, raw, "verify", StatusComplete, CardMoved, "operator", "", "")
	_, err = local.UpdateCard(view, task.ID, before.Revision, CardUpdate{Phase: "verify", Status: StatusQueued, Actor: "operator"}, false)
	require(t, err)
	_, err = local.commitCard(mutation, nil, nil, nil)
	assertError(t, err, ErrConflict)

	local.now = func() time.Time { return time.Date(11000, 1, 1, 0, 0, 0, 0, time.UTC) }
	current, err := local.GetTask(owner, task.ID)
	require(t, err)
	_, err = local.UpdateCard(view, task.ID, current.Revision, CardUpdate{Phase: "verify", Status: StatusFailed, Actor: "clock test"}, false)
	assertError(t, err, ErrInvalid)
	assertError(t, local.FinishCardRun(owner, task.ID, run, current.Revision, true), ErrInvalid)

	require(t, db.WriteIf(nil, []store.Change{{Namespace: flowNamespace, Key: string(owner), Value: []byte("{}")}},
		[]store.NewEvent{{Namespace: "fixture", Data: []byte("{}")}}))
	_, err = local.UpdateCard(view, task.ID, current.Revision, CardUpdate{Phase: "verify", Status: StatusComplete, Actor: "operator"}, false)
	assertError(t, err, store.ErrCorrupt)
}

func TestCardMoveKeepsInterruptedClaimReleasable(t *testing.T) {
	f := interruptedAutopilot(t, true)
	view := FlowView{ProjectID: f.task.ProjectID, Definition: flow.Default()}
	free, err := f.local.UpdateCard(view, f.task.ID, f.task.Revision,
		CardUpdate{Phase: PhaseQA, Status: StatusBlocked, Actor: "operator"}, false)
	require(t, err)
	input := releaseInput(f)
	input.ResolveInbox = true
	calls := 0
	task, receipt, err := f.local.ReleaseInterruptedClaim(view.ProjectID, free.Task.ID, free.Task.Revision, input, clearCheck(t, &calls))
	require(t, err)
	assertEqual(t, calls, 1)
	assertEqual(t, receipt.RunID, f.run.ID)
	assertEqual(t, task.Phase, free.Task.Phase)
	assertEqual(t, task.Status, free.Task.Status)
	assertEqual(t, task.Revision, free.Task.Revision+1)
}

func TestCardUpdateRejectsMissingIdentityAndCorruptLegacySubjects(t *testing.T) {
	local, db, _, owner, task := workflowFixture(t)
	view := FlowView{ProjectID: owner, Definition: flow.Default()}
	move := CardUpdate{Actor: "fixture", Phase: PhaseQA, Status: StatusComplete}
	for _, subject := range []struct {
		id       TaskID
		revision uint64
		want     error
	}{{task.ID, 0, ErrInvalid}, {taskID(42), task.Revision, ErrNotFound}} {
		before := inboxEvents(t, db)
		got, err := local.UpdateCard(view, subject.id, subject.revision, move, false)
		assertError(t, err, subject.want)
		assertEqual(t, got, CardReceipt{})
		assertEqual(t, inboxEvents(t, db), before)
	}
	for _, defect := range []struct {
		name string
		edit func(*Task)
	}{
		{"impossible legacy split", func(t *Task) {
			t.Split = SplitOrigin{ParentID: taskID(99), ParentRevision: 1, Title: t.Title, Actor: "fixture"}
		}},
		{"dangling legacy investigation retry", func(t *Task) {
			t.LastInvestigationRetry = RunID("run_" + strings.Repeat("a", 32))
		}},
	} {
		t.Run(defect.name, func(t *testing.T) {
			damaged := task
			defect.edit(&damaged)
			replaceEligibilityRow(t, db, taskNamespace(owner), string(task.ID), tadRaw(t, damaged))
			before := inboxEvents(t, db)
			_, err := local.GetTask(owner, task.ID)
			assertError(t, err, store.ErrCorrupt)
			_, err = local.UpdateCard(view, task.ID, task.Revision, move, false)
			assertError(t, err, store.ErrCorrupt)
			assertEqual(t, inboxEvents(t, db), before)
		})
	}
}

func TestCorrectionRunningReportIsNotTerminal(t *testing.T) {
	local, _ := backendFixture(t)
	owner := createProject(t, local, projectID(93)).ID
	view := FlowView{ProjectID: owner, Definition: flow.Default()}
	task, err := local.CreateFlowTask(view, NewTask{Title: "Run reports progress"})
	require(t, err)
	run := RunID("run_" + strings.Repeat("c", 32))
	_, err = local.UpdateCard(view, task.ID, task.Revision, CardUpdate{Status: StatusRunning, Actor: "fixture", RunID: run, Summary: "Still running."}, true)
	require(t, err)
	require(t, local.FinishCardRun(owner, task.ID, run, task.Revision, false))
	task, err = local.GetTask(owner, task.ID)
	require(t, err)
	assertEqual(t, task.Status, StatusFailed)
	inbox, err := local.ListInboxEntries(owner, InboxFilter{}, PageRequest{})
	require(t, err)
	assertEqual(t, len(inbox.Items), 1)
}
