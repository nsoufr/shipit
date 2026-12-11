package tracking

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/contribyard/shipit/internal/store"
)

// ReconcileAutopilotPrerequisites runs for trusted autopilot phases even if
// their toggles are off. Unchanged cards use only the read transaction.
func (l *Local) ReconcileAutopilotPrerequisites(ctx context.Context, v FlowView) error {
	if v.ExecutionPaused || v.ObservationUnavailable || v.Source == "user" && v.Problem != "" {
		return nil
	}
	if err := l.ensureDependencyPlacements(); err != nil {
		return err
	}
	namespace := taskNamespace(v.ProjectID)
	names := v.Definition.Names()
	done := slices.Index(names, v.Definition.Done)
	rule := autopilotClaim{Done: Phase(v.Definition.Done), AfterDone: strings.Join(names[done+1:], "/")}
	at := l.now().UTC()
	cursor := ""
	for ctx.Err() == nil {
		var cards []Task
		err := l.db.ReadRecords(func(db store.RecordView) error {
			graph, _, err := readTaskGraph(db, v.ProjectID)
			if err != nil {
				return err
			}
			rows, _ := db.Scan(namespace, cursor, MaxPageSize)
			for _, row := range rows {
				task, err := decodeTask(namespace, row.Key, row.Value)
				if err != nil {
					return err
				}
				if _, declared := v.autopilotPhase(string(task.Phase)); !declared || !v.PhaseTrusted(string(task.Phase)) {
					continue
				}
				mutation, err := prerequisitePosition(db, task, graph, rule, at)
				if err != nil {
					return err
				}
				if mutation.Task.ID != "" {
					cards = append(cards, task)
				}
			}
			cursor = ""
			if len(rows) == MaxPageSize {
				cursor = rows[len(rows)-1].Key
			}
			return nil
		})
		if err != nil {
			return err
		}
		for _, task := range cards {
			if err := l.reconcilePrerequisiteCard(ctx, v, task, rule, at); err != nil && !errors.Is(err, ErrConflict) {
				return err
			}
		}
		if cursor == "" {
			return nil
		}
	}
	return ctx.Err()
}

func (l *Local) reconcilePrerequisiteCard(ctx context.Context, v FlowView, seen Task, rule autopilotClaim, at time.Time) error {
	return l.db.WriteFromViewContext(ctx, func(db store.RecordView) ([]store.Change, []store.NewEvent, error) {
		control, _, err := readProjectExecution(db, v.ProjectID)
		if err != nil || control.State != ExecutionEnabled {
			return nil, nil, err
		}
		if err := checkFlowDigest(db, v.ProjectID, v.AcceptedDigest, string(seen.Phase)); err != nil {
			return nil, nil, err
		}
		task, err := readWorkflowTask(db, v.ProjectID, seen.ID, seen.Revision)
		if err != nil {
			return nil, nil, err
		}
		graph, _, err := readTaskGraph(db, v.ProjectID)
		if err != nil {
			return nil, nil, err
		}
		mutation, err := prerequisitePosition(db, task, graph, rule, at)
		if err != nil || mutation.Task.ID == "" {
			return nil, nil, err
		}
		change, _ := deliveryWrite(taskNamespace(v.ProjectID), string(task.ID), mutation.Task)
		return trackingBatch([]store.Change{change}, mutation.Audit)
	})
}

func autopilotPrerequisite(db recordGetter, task Task, id TaskID, rule autopilotClaim) (Task, bool, error) {
	prerequisite, _, err := readStoredTask(db, task.ProjectID, id, decodeReservationTask)
	if err != nil {
		return Task{}, false, err
	}
	ready, err := enteredDone(db, prerequisite, rule)
	return prerequisite, ready, err
}

func prerequisitePosition(db recordGetter, task Task, graph taskGraph, rule autopilotClaim, at time.Time) (CardReceipt, error) {
	if task.Status != StatusQueued && (task.Status != StatusBlocked || task.PrerequisiteWait == "") {
		return CardReceipt{}, nil
	}
	var waits []string
	var marker string
	for _, id := range graph.Dependencies[task.ID] {
		prerequisite, ready, err := autopilotPrerequisite(db, task, id, rule)
		if err != nil {
			return CardReceipt{}, err
		}
		if ready {
			continue
		}
		waits = append(waits, fmt.Sprintf("%s (%s/%s)", id, prerequisite.Phase, prerequisite.Status))
		if marker == "" {
			marker = fmt.Sprintf("%.8s · %s", id, prerequisite.Status)
		}
	}
	if marker == task.PrerequisiteWait || task.Revision == math.MaxUint64 {
		return CardReceipt{}, nil
	}
	status, kind, summary := StatusBlocked, "task.prerequisite_blocked", "Waiting for prerequisites: "+strings.Join(waits, ", ")
	if marker == "" {
		status, kind, summary = StatusQueued, "task.prerequisite_unblocked", "All prerequisites are satisfied."
	}
	mutation := cardPosition(task, task.Phase, status, kind, autopilotActor, summary, "", at)
	mutation.Task.PrerequisiteWait = marker
	return mutation, nil
}
