package tracking

import (
	"bytes"
	"encoding/json"
	"strings"

	"github.com/contribyard/shipit/internal/flow"
	"github.com/contribyard/shipit/internal/store"
)

const dependencyPlacementNamespace = "execution.dependency_placement"

const dependencyPlacementBackfilled = "backfilled"

var dependencyPlacementWitness = []byte("1")

// Placement witnesses are independent of the active flow. The current flow
// determines which witnesses satisfy a dependency, even after a flow edit.
func dependencyPlacementWrites(changes []store.Change, event AuditEvent) []store.Change {
	if !event.TaskID.Valid() || !event.ProjectID.Valid() || !flow.ValidName(string(event.Phase)) ||
		(event.PreviousPhase == "" && !metricCreation(event.Kind)) {
		return changes
	}
	task := Task{ID: event.TaskID, ProjectID: event.ProjectID}
	if event.Phase != event.PreviousPhase {
		changes = append(changes, dependencyPlacementWrite(task, event.Phase, false))
	}
	if event.Status == StatusComplete && (event.Phase != event.PreviousPhase || event.PreviousStatus != StatusComplete) {
		changes = append(changes, dependencyPlacementWrite(task, event.Phase, true))
	}
	return changes
}

func dependencyPlacementKey(task Task, phase Phase, complete bool) string {
	key := string(task.ProjectID) + "/" + string(task.ID) + "/" + string(phase)
	if complete {
		key += "/complete"
	}
	return key
}

func dependencyPlacementWrite(task Task, phase Phase, complete bool) store.Change {
	return store.Change{Namespace: dependencyPlacementNamespace, Key: dependencyPlacementKey(task, phase, complete), Value: dependencyPlacementWitness}
}

func readPlacementWitness(db recordGetter, key string) (bool, error) {
	raw, err := db.Get(dependencyPlacementNamespace, key)
	switch {
	case err != nil || raw == nil:
		return false, err
	case !bytes.Equal(raw, dependencyPlacementWitness):
		return false, store.ErrCorrupt
	default:
		return true, nil
	}
}

// Older databases lack witnesses for historical placements. Publish the
// backfill and its marker together under the same writer as live audit writes.
func (l *Local) ensureDependencyPlacements() error {
	var ready bool
	err := l.db.ReadRecords(func(db store.RecordView) error {
		var err error
		ready, err = readPlacementWitness(db, dependencyPlacementBackfilled)
		return err
	})
	if err != nil || ready {
		return err
	}
	return l.db.MaterializeIndex(dependencyPlacementNamespace, backfillDependencyPlacements)
}

func backfillDependencyPlacements(db store.RecordView) ([]store.Record, error) {
	if ready, err := readPlacementWitness(db, dependencyPlacementBackfilled); err != nil || ready {
		return nil, err
	}
	witnesses := make(map[string]store.Record)
	var placements [2]store.Change
	for after := uint64(0); ; {
		events := db.Events(after, MaxPageSize)
		for _, event := range events {
			if event.Namespace != auditNamespace {
				continue
			}
			var audit AuditEvent
			if json.Unmarshal(event.Data, &audit) != nil {
				return nil, store.ErrCorrupt
			}
			for _, change := range dependencyPlacementWrites(placements[:0], audit) {
				witnesses[change.Key] = store.Record{Key: change.Key, Value: change.Value}
			}
		}
		if len(events) < MaxPageSize {
			break
		}
		after = events[len(events)-1].ID
	}
	rows := make([]store.Record, 0, len(witnesses)+1)
	for _, witness := range witnesses {
		rows = append(rows, witness)
	}
	return append(rows, store.Record{Key: dependencyPlacementBackfilled, Value: dependencyPlacementWitness}), nil
}

func enteredDone(db recordGetter, task Task, claim autopilotClaim) (bool, error) {
	reached, err := readPlacementWitness(db, dependencyPlacementKey(task, claim.Done, true))
	if err != nil || reached || claim.AfterDone == "" {
		return reached, err
	}
	for name := range strings.SplitSeq(claim.AfterDone, "/") {
		reached, err := readPlacementWitness(db, dependencyPlacementKey(task, Phase(name), false))
		if err != nil || reached {
			return reached, err
		}
	}
	return false, nil
}
