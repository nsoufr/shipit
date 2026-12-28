package tracking

import (
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/flow"
	"github.com/contribyard/shipit/internal/store"
)

type legacyHistoryFixture struct {
	Task      Task
	Decisions Page[HumanDecision]
	local     *Local
	db        *store.Store
}

// openLegacyHistory opens the database of a task that the previous workflow
// took from release to monitoring, against synthetic providers.
func openLegacyHistory(t *testing.T) legacyHistoryFixture {
	t.Helper()
	f := legacyHistoryFixture{db: openRetiredDatabase(t, "legacy-history.db.gz")}
	f.local = NewLocal(f.db, func() time.Time { return f.Task.UpdatedAt.Add(time.Hour) })
	projects, err := f.local.ListProjects(PageRequest{})
	require(t, err)
	tasks, err := f.local.ListTasks(projects.Items[0].ID, PageRequest{})
	require(t, err)
	assertEqual(t, len(tasks.Items), 1)
	f.Task = tasks.Items[0]
	f.Decisions, err = f.local.ListTaskDecisions(f.Task.ProjectID, f.Task.ID, PageRequest{})
	require(t, err)
	return f
}

// The board shows an old task where its workflow left it. Its delivery and
// monitoring place no other card.
func TestRetiredWorkflowHistoryKeepsBoardPlacement(t *testing.T) {
	f := openLegacyHistory(t)
	owner, task := f.Task.ProjectID, f.Task
	assertEqual(t, len(f.Decisions.Items), 1)
	for _, phase := range []Phase{task.Phase, PhaseShip, PhaseTAD} {
		q := OverviewRequest{ProjectID: owner, Phase: phase}
		board, err := f.local.Overview(t.Context(), q)
		require(t, err)
		assertEqual(t, board.Matches(q), true)
		if phase == task.Phase {
			assertEqual(t, len(board.Cards), 1)
			assertEqual(t, board.Cards[0].Status, task.Status)
		} else {
			assertEqual(t, len(board.Cards), 0)
		}
	}
}

func TestArchivedTaskAcceptsFlowMoveAndRelationshipEdit(t *testing.T) {
	f := openLegacyHistory(t)
	owner, id := f.Task.ProjectID, f.Task.ID
	def := flow.Default()
	moved, err := f.local.UpdateCard(FlowView{ProjectID: owner, Definition: def}, id, f.Task.Revision,
		CardUpdate{Phase: PhaseTAD, Status: StatusBlocked, Actor: "fixture"}, false)
	require(t, err)
	child := createTask(t, f.local, owner)
	require(t, f.local.AttachTask(owner, child.ID, id))
	url := "https://example.invalid/new/pull/1"
	updated, err := f.local.UpdateTask(owner, id, moved.Task.Revision, TaskDraft{Title: moved.Task.Title, PRURL: &url})
	require(t, err)
	got, err := f.local.GetTask(owner, id)
	require(t, err)
	assertEqual(t, got.Phase, PhaseTAD)
	assertEqual(t, got.Status, StatusBlocked)
	assertEqual(t, got.PRURL, updated.PRURL)
	assertEqual(t, got.Plan, f.Task.Plan)
	assertEqual(t, got.PR, f.Task.PR)
	decisions, err := f.local.ListTaskDecisions(owner, id, PageRequest{})
	require(t, err)
	assertEqual(t, decisions, f.Decisions)
}

func TestRetiredMonitoringClaimRecovery(t *testing.T) {
	for _, scenario := range []struct {
		name string
		want RecoveryDisposition
	}{{"prepared", RecoveryNoLaunch}, {"intended", RecoveryUncertain}} {
		t.Run(scenario.name, func(t *testing.T) {
			db := openRetiredDatabase(t, "legacy-"+scenario.name+".db.gz")
			rows, err := db.Scan(reservationActiveNamespace, "", 2)
			require(t, err)
			assertEqual(t, len(rows), 1)
			owner, taskID := parseReservationActiveKey(rows[0].Key)
			claim := ClaimID(rows[0].Value)
			runID := runIDForClaim(claim)
			l := NewLocal(db, func() time.Time { return fixtureTime.Add(time.Hour) })
			task, err := l.GetTask(owner, taskID)
			require(t, err)
			require(t, l.RecoverInterruptedExecutions(t.Context()))
			receipt, err := l.GetRecoveryReceipt(owner, claim)
			require(t, err)
			assertEqual(t, receipt.Disposition, scenario.want)
			assertEqual(t, receipt.RunID, runID)
			ledger := l.Reservations(reservationSettings(t, ""))
			if scenario.want == RecoveryUncertain {
				active, err := ledger.ActiveForTask(owner, taskID)
				require(t, err)
				assertEqual(t, active.ID, claim)
				entry, err := l.GetInboxEntry(owner, receipt.InboxID)
				require(t, err)
				assertEqual(t, entry.Kind, InboxInterruptedRun)
				input := ClaimReleaseInput{RunID: runID, Actor: "fixture", Note: "Fixture process is absent.", ResolveInbox: true}
				inspected := 0
				released, release, err := l.ReleaseInterruptedClaim(owner, taskID, task.Revision, input, clearCheck(t, &inspected))
				require(t, err)
				assertEqual(t, inspected, 1)
				assertEqual(t, release.ClaimID, claim)
				assertEqual(t, released.Phase, task.Phase)
				assertEqual(t, released.Status, task.Status)
			} else {
				assertEqual(t, receipt.InboxID, InboxID(""))
			}
			_, err = ledger.ActiveForTask(owner, taskID)
			assertError(t, err, ErrNotFound)
			prior := inboxEvents(t, db)
			require(t, l.RecoverInterruptedExecutions(t.Context()))
			assertEqual(t, inboxEvents(t, db), prior)
		})
	}
}
