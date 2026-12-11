package tracking

import (
	"encoding/json"
	"math"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/flow"
	"github.com/contribyard/shipit/internal/store"
)

func writeHandoffGraph(t *testing.T, db *store.Store, graph taskGraph) {
	t.Helper()
	raw, err := json.Marshal(graph)
	require(t, err)
	replaceEligibilityRow(t, db, relationshipNamespace, string(graph.ProjectID), raw)
}

func TestGenericSplitUsesParentPhaseWithoutPlan(t *testing.T) {
	l, db := backendFixture(t)
	owner := createProject(t, l, projectID(1)).ID
	def := flow.Definition{Phases: []flow.Phase{{Name: "triage"}, {Name: "review"}}, Done: "review"}
	view := FlowView{ProjectID: owner, Definition: def}
	parent, err := l.CreateFlowTask(view, NewTask{Title: "Original card"})
	require(t, err)
	moved, err := l.UpdateCard(view, parent.ID, parent.Revision,
		CardUpdate{Phase: "review", Status: StatusComplete, Actor: "operator"}, false)
	require(t, err)
	input := SplitInput{ChildID: taskID(55), Scope: "Independent part", SplitOrigin: SplitOrigin{
		ParentID: parent.ID, ParentRevision: moved.Task.Revision, Title: "Part", Actor: "operator",
	}}
	old := input
	old.ParentRevision--
	_, err = l.SplitTask(owner, old)
	assertError(t, err, ErrConflict)
	split, err := l.SplitTask(owner, input)
	require(t, err)
	assertEqual(t, split.ParentID, parent.ID)
	assertEqual(t, split.Task.Phase, Phase("review"))
	assertEqual(t, split.Task.Status, StatusQueued)
	assertEqual(t, split.Task.OriginalReport, input.Scope)
	assertEqual(t, split.Task.Split.SharedPlan, PlanVersion{})
	assertEqual(t, split.Task.FlowCard, true)
	published, err := l.GetTask(owner, input.ChildID)
	require(t, err)
	assertEqual(t, published, split.Task)
	assertEqual(t, len(inboxEvents(t, db)), 4)

	require(t, l.DetachTask(owner, split.Task.ID, parent.ID))
	before := inboxEvents(t, db)
	replayed, err := l.SplitTask(owner, input)
	require(t, err)
	assertEqual(t, replayed.Task, split.Task)
	assertEqual(t, replayed.ParentID, TaskID(""))
	assertEqual(t, inboxEvents(t, db), before)
	conflict := input
	conflict.Scope = "Different work"
	_, err = l.SplitTask(owner, conflict)
	assertError(t, err, ErrConflict)
	assertEqual(t, inboxEvents(t, db), before)

	key := string(split.Task.ID)
	raw, err := db.Get(splitNamespace(owner), key)
	require(t, err)
	replaceEligibilityRow(t, db, splitNamespace(owner), key, nil)
	_, err = l.GetTask(owner, split.Task.ID)
	assertError(t, err, store.ErrCorrupt)
	replaceEligibilityRow(t, db, splitNamespace(owner), key, raw)
	_, err = l.GetTask(owner, split.Task.ID)
	require(t, err)
}

func TestGenericSplitValidatesAtomicGraphAndTaskPublication(t *testing.T) {
	for _, problem := range []string{"invalid request", "bad child row", "bad graph", "missing parent", "generation limit", "task changed"} {
		t.Run(problem, func(t *testing.T) {
			l, db := backendFixture(t)
			owner := createProject(t, l, projectID(1)).ID
			parent := createTask(t, l, owner)
			input := SplitInput{ChildID: taskID(55), Scope: "Independent part", SplitOrigin: SplitOrigin{
				ParentID: parent.ID, ParentRevision: parent.Revision, Title: "Part", Actor: "operator",
			}}
			want := ErrConflict
			switch problem {
			case "invalid request":
				input.ChildID = input.ParentID
				want = ErrInvalid
			case "bad child row":
				replaceEligibilityRow(t, db, taskNamespace(owner), string(input.ChildID), []byte("{}"))
				want = store.ErrCorrupt
			case "bad graph":
				replaceEligibilityRow(t, db, relationshipNamespace, string(owner), []byte("{}"))
				want = store.ErrCorrupt
			case "missing parent":
				input.ParentID = taskID(95)
				want = ErrNotFound
			case "generation limit":
				graph, _, err := l.readTaskGraph(owner)
				require(t, err)
				graph.Generations = map[TaskID]uint64{parent.ID: math.MaxUint64}
				writeHandoffGraph(t, db, graph)
			case "task changed":
				original := l
				l = NewLocal(db, func() time.Time {
					_, err := original.UpdateTask(owner, parent.ID, parent.Revision, TaskDraft{Title: "Edited source"})
					require(t, err)
					return fixtureTime
				})
			}
			receipt, err := l.SplitTask(owner, input)
			assertError(t, err, want)
			assertEqual(t, receipt, SplitReceipt{})
			row, err := db.Get(splitNamespace(owner), string(taskID(55)))
			require(t, err)
			assertEqual(t, row, []byte(nil))
		})
	}
}
