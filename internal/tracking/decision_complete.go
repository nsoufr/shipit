package tracking

import (
	"github.com/contribyard/shipit/internal/store"
)

// completionConditions checks the store preconditions of a Complete
// decision and returns the conditions that fence them in its commit: no run
// holds the task's execution claim, the task has no confirmed delivery, and
// every child is delivered or itself completed outside Shipit.
func completionConditions(db recordGetter, task Task) ([]store.Condition, error) {
	claimKey := reservationActiveKey(task.ProjectID, task.ID)
	claim, err := db.Get(reservationActiveNamespace, claimKey)
	if err != nil {
		return nil, err
	}
	if claim != nil {
		return nil, ErrDecisionClaim
	}
	conditions := []store.Condition{{Namespace: reservationActiveNamespace, Key: claimKey}}
	graph, rawGraph, err := readTaskGraph(db, task.ProjectID)
	if err != nil {
		return nil, err
	}
	conditions = append(conditions, store.Condition{Namespace: relationshipNamespace, Key: string(task.ProjectID), Expected: rawGraph})
	key := buildIndexKey(task.ProjectID, task.ID)
	for _, namespace := range []string{deliveryLatest, aggregateDelivery} {
		raw, err := db.Get(namespace, key)
		if err != nil {
			return nil, err
		}
		conditions = append(conditions, store.Condition{Namespace: namespace, Key: key, Expected: raw})
	}
	// A stopped task hides its delivery; completion still must not
	// replace a confirmed one.
	unstopped := task
	unstopped.Stopped = false
	outcome, err := inspectDeliveryGraph(db, unstopped, graph)
	if err != nil {
		return nil, err
	}
	if outcome.State == DeliveryDeployed {
		return nil, ErrDecisionDelivered
	}
	for _, id := range deliveryChildren(graph, task.ID) {
		child, raw, err := readTask(db, task.ProjectID, id)
		if err != nil {
			return nil, err
		}
		conditions = append(conditions, store.Condition{Namespace: taskNamespace(task.ProjectID), Key: string(id), Expected: raw})
		if child.CompletedOutside() {
			continue
		}
		outcome, err := inspectDeliveryGraph(db, child, graph)
		if err != nil {
			return nil, err
		}
		if outcome.State != DeliveryDeployed {
			return nil, ErrDecisionChildren
		}
	}
	return conditions, nil
}
