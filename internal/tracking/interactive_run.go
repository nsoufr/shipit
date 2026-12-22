package tracking

import (
	"errors"

	"github.com/contribyard/shipit/internal/store"
)

func (l *Local) ConfirmInteractiveLaunch(grant HarnessLaunch) error {
	run := grant.run
	if !run.Interactive {
		return ErrInvalid
	}
	return cardWriteError(l.db.WriteFromView(func(db store.RecordView) ([]store.Change, []store.NewEvent, error) {
		current, binding, err := readRun(db, run.ProjectID, run.ID)
		if err != nil {
			return nil, nil, err
		}
		row, err := readHarnessExecution(db, current, binding.claim)
		if err != nil {
			return nil, nil, err
		}
		if current != run || row.InteractiveStarted || row.Completion != nil || binding.claim.Revision != 1 ||
			binding.task.Revision != run.TaskRevision || binding.task.Status != StatusQueued {
			return nil, nil, ErrConflict
		}
		mutation := cardPosition(binding.task, run.Phase, StatusRunning, "task.run_started", "shipit", run.Skill, run.ID, l.now().UTC())
		taskChange, taskErr := trackingChange(taskNamespace(run.ProjectID), string(run.TaskID), mutation.Task)
		row.InteractiveStarted = true
		rowChange, event, rowErr := harnessWrite(row)
		changes, events, auditErr := trackingBatch([]store.Change{taskChange, rowChange}, mutation.Audit)
		return changes, append(events, event), errors.Join(taskErr, rowErr, auditErr)
	}))
}

func (l *Local) InteractiveRunReported(grant HarnessLaunch) (bool, error) {
	run := grant.run
	marker, _, err := read(l.db, cardRunNamespace(run.ProjectID, run.TaskID), string(run.ID), decodeCardRun)
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	return marker.TerminalReport, err
}

func (grant HarnessLaunch) Run() Run { return grant.run }
