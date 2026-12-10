package tracking

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/contribyard/shipit/internal/store"
)

// failingGetter fails the nth read of a namespace, counting from one.
type failingGetter struct {
	recordGetter
	namespace string
	nth       int
}

func (g *failingGetter) Get(namespace, key string) ([]byte, error) {
	if namespace == g.namespace {
		if g.nth--; g.nth == 0 {
			return nil, store.ErrCorrupt
		}
	}
	return g.recordGetter.Get(namespace, key)
}

// Every store read behind a completion fails closed.
func TestCompletionConditionsFailClosed(t *testing.T) {
	local, db, _, owner, parent := workflowFixture(t)
	child := createTask(t, local, owner)
	require(t, local.AttachTask(owner, child.ID, parent.ID))
	parent, err := local.GetTask(owner, parent.ID)
	require(t, err)
	_, err = completionConditions(db, parent)
	assertError(t, err, ErrDecisionChildren)
	for _, fault := range []struct {
		namespace string
		nth       int
	}{
		{reservationActiveNamespace, 1},
		{relationshipNamespace, 1},
		{deliveryLatest, 1},
		{aggregateDelivery, 1},
		{aggregateDelivery, 2},
		{taskNamespace(owner), 3},
		{deliveryLatest, 2},
	} {
		_, err := completionConditions(&failingGetter{db, fault.namespace, fault.nth}, parent)
		if !errors.Is(err, store.ErrCorrupt) {
			t.Fatalf("%s/%d: %v", fault.namespace, fault.nth, err)
		}
	}
	var refs CommitRefs
	for _, raw := range []string{`{}`, `[]`, `[""]`, `["a","b","c","d","e","f","g","h","i"]`} {
		if err := json.Unmarshal([]byte(raw), &refs); err == nil {
			t.Fatalf("accepted %s", raw)
		}
	}
	require(t, json.Unmarshal([]byte(`["abc1234"]`), &refs))
	out, err := json.Marshal(CommitRefs{})
	require(t, err)
	assertEqual(t, string(out), "[]")
	_, _, err = local.RecordHumanDecision(owner, parent.ID, 0, completeInput(parent, PlanVersion{}))
	assertError(t, err, ErrInvalid)
	_, _, err = local.RecordHumanDecision(owner, taskID(99), 1, completeInput(parent, PlanVersion{}))
	assertError(t, err, ErrNotFound)
}

// Only a return to shaping can reopen, and a reopening retries no
// investigation.
func TestReopenedDecisionShape(t *testing.T) {
	local, _, _, _, task := workflowFixture(t)
	task, _ = decide(t, local, shape(t, local, task), Stop, PlanVersion{})
	_, d := decide(t, local, task, ReturnToShaping, PlanVersion{})
	assertEqual(t, d.Reopened, true)
	assertEqual(t, d.Valid(), true)
	stop := d
	stop.Action = Stop
	assertEqual(t, stop.Valid(), false)
	retried := d
	retried.InvestigationFailure = RunID("run_" + "00000000000000000000000000000001")
	assertEqual(t, retried.Valid(), false)
}
