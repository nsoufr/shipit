package tracking

import (
	"context"
	"errors"
	"fmt"
	"math"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/contribyard/shipit/internal/flow"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
)

func prerequisiteRule(definition flow.Definition) autopilotClaim {
	names := definition.Names()
	done := slices.Index(names, definition.Done)
	return autopilotClaim{Done: Phase(definition.Done), AfterDone: strings.Join(names[done+1:], "/")}
}

// HasDaemonPrerequisiteBlocks lets the worker skip resolving projects with
// neither an autopilot declaration nor a daemon block left by an earlier flow.
func (l *Local) HasDaemonPrerequisiteBlocks(owner project.ID) (bool, error) {
	namespace := taskNamespace(owner)
	var fault error
	for after := ""; ; {
		rows, err := l.db.Scan(namespace, after, MaxPageSize)
		if err != nil {
			return false, err
		}
		for _, row := range rows {
			task, err := decodeTask(namespace, row.Key, row.Value)
			if err != nil {
				fault = err
				continue
			}
			if task.PrerequisiteWait != "" {
				return true, nil
			}
		}
		if len(rows) < MaxPageSize {
			return false, fault
		}
		after = rows[len(rows)-1].Key
	}
}

// ReconcileAutopilotPrerequisites runs for trusted autopilot phases even if
// their toggles are off. Unchanged cards use only the read transaction.
func (l *Local) ReconcileAutopilotPrerequisites(ctx context.Context, v FlowView) error {
	if v.ExecutionPaused || v.ObservationUnavailable || v.Source == "user" && v.Problem != "" {
		return nil
	}
	current, err := l.CurrentFlow(v)
	if err != nil {
		return err
	}
	// A superseded observation cannot authorize writes against a newly
	// accepted definition. A first repository observation needs acceptance.
	if current.AcceptedDigest != v.AcceptedDigest || current.Source == "repository" && current.AcceptedRepository == nil ||
		v.Repository != nil && current.AcceptedRepository == nil {
		return nil
	}
	v = current
	if v.Source == "repository" && len(v.Paused) == len(v.Definition.Phases) {
		return nil
	}
	namespace := taskNamespace(v.ProjectID)
	rule := prerequisiteRule(v.Definition)
	var fault error
	for cursor := ""; ; {
		if ctx.Err() != nil {
			return errors.Join(fault, ctx.Err())
		}
		var rows []store.Record
		var enabled bool
		err := l.db.ReadRecords(func(db store.RecordView) error {
			var err error
			rows, err = db.Scan(namespace, cursor, MaxPageSize)
			if err != nil {
				return err
			}
			control, _, err := readProjectExecution(db, v.ProjectID)
			enabled = control.State == ExecutionEnabled
			return err
		})
		if err != nil || !enabled {
			return errors.Join(fault, err)
		}
		if cursor == "" {
			if err := l.ensureDependencyPlacements(); err != nil {
				return err
			}
		}
		at := l.now().UTC()
		var cards []Task
		err = l.db.ReadRecords(func(db store.RecordView) error {
			graph, _, err := readTaskGraphScoped(db, v.ProjectID, false)
			if err != nil {
				return err
			}
			for _, row := range rows {
				task, err := decodeTask(namespace, row.Key, row.Value)
				if err != nil {
					fault = err
					continue
				}
				if slices.Contains(v.Paused, string(task.Phase)) {
					continue
				}
				_, declared := v.autopilotPhase(string(task.Phase))
				mutation, err := prerequisitePosition(db, task, graph, rule, declared, at)
				if err != nil {
					fault = err
					continue
				}
				if mutation.Task.ID != "" {
					if err := validateSplitPublication(db, v.ProjectID, task.ID, task); err != nil {
						fault = err
						continue
					}
					cards = append(cards, task)
				}
			}
			return nil
		})
		if err != nil {
			return errors.Join(fault, err)
		}
		for _, task := range cards {
			if err := l.reconcilePrerequisiteCard(ctx, v, task, rule, at); err != nil && !errors.Is(err, ErrConflict) {
				fault = err
			}
		}
		if len(rows) < MaxPageSize {
			return fault
		}
		cursor = rows[len(rows)-1].Key
	}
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
		current, err := readEffectiveFlow(db, v)
		if err != nil {
			return nil, nil, err
		}
		if !reflect.DeepEqual(current.Definition, v.Definition) {
			return nil, nil, ErrConflict
		}
		task, err := readWorkflowTask(db, v.ProjectID, seen.ID, seen.Revision)
		if err != nil {
			return nil, nil, err
		}
		graph, _, err := readTaskGraphScoped(db, v.ProjectID, false)
		if err != nil {
			return nil, nil, err
		}
		_, declared := v.autopilotPhase(string(task.Phase))
		mutation, err := prerequisitePosition(db, task, graph, rule, declared, at)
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

func prerequisitePosition(db recordGetter, task Task, graph taskGraph, rule autopilotClaim, declared bool, at time.Time) (CardReceipt, error) {
	blocked := task.Status == StatusBlocked && task.PrerequisiteWait != ""
	if task.Revision == math.MaxUint64 || !blocked && (!declared || task.Status != StatusQueued) {
		return CardReceipt{}, nil
	}
	var waits []string
	if declared {
		for _, id := range graph.Dependencies[task.ID] {
			prerequisite, ready, err := autopilotPrerequisite(db, task, id, rule)
			if err != nil {
				return CardReceipt{}, err
			}
			if !ready {
				if blocked {
					return CardReceipt{}, nil
				}
				waits = append(waits, fmt.Sprintf("%s (%s/%s)", id, prerequisite.Phase, prerequisite.Status))
			}
		}
	}
	if len(waits) != 0 {
		mutation := cardPosition(task, task.Phase, StatusBlocked, "task.prerequisite_blocked", autopilotActor,
			"Waiting for prerequisites: "+strings.Join(waits, ", "), "", at)
		mutation.Task.PrerequisiteWait = "blocked"
		return mutation, nil
	}
	if !blocked {
		return CardReceipt{}, nil
	}
	summary := "All prerequisites are satisfied."
	if !declared {
		summary = "This phase no longer declares an autopilot."
	}
	mutation := cardPosition(task, task.Phase, StatusQueued, "task.prerequisite_unblocked", autopilotActor, summary, "", at)
	mutation.Task.PrerequisiteWait = ""
	return mutation, nil
}
