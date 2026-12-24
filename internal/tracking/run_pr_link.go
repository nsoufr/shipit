package tracking

import (
	"errors"
	"slices"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
)

// ErrRunLink refuses an edit that a run-scoped credential does not cover.
var ErrRunLink = errors.New("a run may only add a missing pull request link to the card it is running")

// LinkRunPR lets a run add the pull request link to the card it is running.
// The draft is the complete edit the run sent. Any other change in it, a
// missing, cleared or replaced link, and a card that left the run are
// refused with ErrRunLink.
func (l *Local) LinkRunPR(owner project.ID, id TaskID, revision uint64, runID RunID, draft TaskDraft) (Task, error) {
	if !validTaskDraft(draft) || draft.PRURL != nil && !validPRURL(*draft.PRURL) {
		return Task{}, ErrInvalid
	}
	var linked Task
	err := l.db.WriteFromView(func(db store.RecordView) ([]store.Change, []store.NewEvent, error) {
		task, err := readWorkflowTask(db, owner, id, revision)
		if err != nil {
			return nil, nil, err
		}
		run, marker, err := readCardRun(db, owner, id, runID)
		if errors.Is(err, ErrConflict) {
			return nil, nil, ErrRunLink
		}
		if err != nil {
			return nil, nil, err
		}
		started, err := run.hasStarted(db)
		if err != nil {
			return nil, nil, inboxReferenceError(err)
		}
		if !started || !task.heldBy(run, marker) || !draft.onlyLinks(task) {
			return nil, nil, ErrRunLink
		}
		draft.Labels = task.Labels
		var event AuditEvent
		linked, event = l.updateTaskContent(task, draft)
		event.Actor, event.RunID = run.Skill, run.ID
		change, encodeErr := trackingChange(taskNamespace(owner), string(id), linked)
		changes, events, auditErr := trackingBatch([]store.Change{change}, event)
		return changes, events, errors.Join(encodeErr, auditErr)
	})
	if err != nil {
		return Task{}, cardWriteError(err)
	}
	return linked, nil
}

// heldBy reports whether the task is still the card the run is running:
// nothing but content edits followed its start or its last progress report.
func (t Task) heldBy(run Run, marker cardRun) bool {
	return run.Skill != "" && !marker.TerminalReport && t.Phase == run.Phase && t.Status == StatusRunning &&
		t.onlyEditedSince(max(marker.ReportRevision, run.TaskRevision+1))
}

// onlyLinks reports whether the draft leaves the task as it is except for a
// link the task does not have yet, or already has.
func (draft TaskDraft) onlyLinks(t Task) bool {
	return draft.PRURL != nil && *draft.PRURL != "" && (t.PRURL == "" || t.PRURL == *draft.PRURL) &&
		draft.Title == t.Title && draft.Description == t.Description && draft.Priority == t.Priority && slices.Equal(draft.Labels, t.Labels)
}
