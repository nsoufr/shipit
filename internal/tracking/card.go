package tracking

import (
	"encoding/json"
	"errors"
	"slices"
	"unicode/utf8"

	"github.com/contribyard/shipit/internal/flow"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
)

const (
	CardMoved    = "task.moved"
	CardReported = "task.reported"
)

// CardUpdate describes a requested position and its audit context. A report
// can keep the current phase, or carry a destination with its own status.
type CardUpdate struct {
	Phase             Phase  `json:"phase,omitempty"`
	Status            Status `json:"status"`
	DestinationStatus Status `json:"destination_status,omitempty"`
	Actor             string `json:"actor"`
	Summary           string `json:"summary,omitempty"`
	RunID             RunID  `json:"run_id,omitempty"`
}

func (u CardUpdate) Valid(report bool) bool {
	if !ValidInboxActor(u.Actor) || !flow.ValidStatus(string(u.Status)) ||
		len(u.Summary) > maxDecisionNote || !utf8.ValidString(u.Summary) || u.RunID != "" && !u.RunID.Valid() {
		return false
	}
	if !report {
		return flow.ValidName(string(u.Phase)) && u.DestinationStatus == "" && u.RunID == ""
	}
	return validText(u.Summary, "") && (u.Phase == "" || flow.ValidName(string(u.Phase))) &&
		(u.DestinationStatus == "" || u.Phase != "" && flow.ValidStatus(string(u.DestinationStatus)))
}

func (u CardUpdate) TargetStatus() Status {
	if u.DestinationStatus != "" {
		return u.DestinationStatus
	}
	return u.Status
}

type CardReceipt struct {
	Task  Task       `json:"task"`
	Audit AuditEvent `json:"audit"`
}

// UpdateCard applies a user move or skill report without legacy evidence gates.
// A card update and any run-report marker commit with the audit event.
func (l *Local) UpdateCard(view FlowView, taskID TaskID, revision uint64, input CardUpdate, report bool) (CardReceipt, error) {
	if !input.Valid(report) {
		return CardReceipt{}, ErrInvalid
	}
	owner := view.ProjectID
	task, previous, err := l.readWorkflowTask(owner, taskID, revision)
	if err != nil {
		return CardReceipt{}, err
	}
	record, raw, err := read(l.db, flowNamespace, string(owner), decodeFlowAcceptance)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return CardReceipt{}, err
	}
	view = view.withAcceptance(record)
	phase := input.Phase
	if phase == "" {
		phase = task.Phase
	} else if !slices.Contains(view.Definition.Names(), string(phase)) {
		return CardReceipt{}, ErrInvalid
	}
	conditions := []store.Condition{{Namespace: flowNamespace, Key: string(owner), Expected: raw}}
	kind := CardMoved
	if report {
		kind = CardReported
	}
	mutation := l.cardMutation(task, previous, phase, input.TargetStatus(), kind, input.Actor, input.Summary, input.RunID)
	if report {
		mutation.Audit.ReportedStatus = input.Status
	}
	var changes []store.Change
	if input.RunID != "" {
		run, _, err := readRun(l.db, owner, input.RunID)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return CardReceipt{}, err
		}
		if run.Skill != "" && (run.TaskID != taskID || run.State != RunLaunchIntended) {
			return CardReceipt{}, ErrConflict
		}
		key := string(input.RunID)
		namespace := cardRunNamespace(owner, taskID)
		marker, before, err := read(l.db, namespace, key, decodeCardRun)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return CardReceipt{}, err
		}
		if marker.Finished {
			return CardReceipt{}, ErrConflict
		}
		marker.ReportRevision = mutation.Task.Revision
		conditions = append(conditions, store.Condition{Namespace: namespace, Key: key, Expected: before})
		changes = append(changes, cardRunChange(namespace, key, marker))
	}
	return l.commitCard(mutation, conditions, changes, nil)
}

type cardMutation struct {
	CardReceipt
	previous []byte
}

func (l *Local) cardMutation(task Task, previous []byte, phase Phase, status Status, kind, actor, summary string, run RunID) cardMutation {
	event := workflowAudit(task, kind)
	event.Actor, event.Summary, event.RunID = actor, summary, run
	if task.Phase != phase || task.Status != status {
		task.FlowCard = true
		task.Stopped = false
		task.BuildDecisionVersion = 0
		task.InvestigationFailure = ""
	}
	task.Phase, task.Status = phase, status
	task.Revision++
	task.UpdatedAt = l.updatedAt(task.UpdatedAt)
	event.Phase, event.Status, event.PR = phase, status, task.PR
	event.Revision, event.At = task.Revision, task.UpdatedAt
	return cardMutation{CardReceipt{task, event}, previous}
}

func (l *Local) commitCard(m cardMutation, conditions []store.Condition, changes []store.Change, events []store.NewEvent) (CardReceipt, error) {
	task := m.Task
	namespace, key := taskNamespace(task.ProjectID), string(task.ID)
	data, err := json.Marshal(task)
	if err != nil {
		return CardReceipt{}, ErrInvalid
	}
	// The audit time is the same already-encoded time as the task's update.
	audit, _ := json.Marshal(m.Audit)
	conditions = append(conditions, store.Condition{Namespace: namespace, Key: key, Expected: m.previous})
	changes = append(changes, store.Change{Namespace: namespace, Key: key, Value: data})
	changes = dependencyPlacementWrites(changes, m.Audit)
	events = append(events, store.NewEvent{Namespace: auditNamespace, Data: audit})
	if err := l.db.WriteIf(conditions, changes, events); err != nil {
		return CardReceipt{}, cardWriteError(err)
	}
	return m.CardReceipt, nil
}

func cardWriteError(err error) error {
	if errors.Is(err, store.ErrConflict) {
		return ErrConflict
	}
	return err
}

type cardRun struct {
	ReportRevision uint64 `json:"report_revision,omitempty"`
	Finished       bool   `json:"finished,omitempty"`
}

func cardRunNamespace(owner project.ID, task TaskID) string {
	return "execution.card_runs." + string(owner) + "." + string(task)
}

func decodeCardRun(_, _ string, value []byte) (cardRun, error) {
	var record cardRun
	if json.Unmarshal(value, &record) != nil || record == (cardRun{}) {
		return cardRun{}, store.ErrCorrupt
	}
	return record, nil
}

func cardRunChange(namespace, key string, marker cardRun) store.Change {
	value, _ := json.Marshal(marker)
	return store.Change{Namespace: namespace, Key: key, Value: value}
}

// FinishCardRun records the outcome of a flow skill run. The runner supplies
// the revision it started at and whether the process crashed. Later operator
// actions win over a stale exit. A repeated exit cannot create another notice.
func (l *Local) FinishCardRun(owner project.ID, taskID TaskID, run RunID, startedRevision uint64, crashed bool) error {
	return l.finishCardRun(owner, taskID, run, startedRevision, crashed, "")
}

// FinishAutopilotCard handles an attempt that failed before launch or a
// launch whose process state cannot be recovered after daemon restart.
func (l *Local) FinishAutopilotCard(run Run, uncertain bool) error {
	revision, notice := autopilotCompletionSubject(run, uncertain)
	return l.finishCardRun(run.ProjectID, run.TaskID, run.ID, revision, true, notice)
}

func autopilotCompletionSubject(run Run, uncertain bool) (uint64, InboxID) {
	revision := run.TaskRevision
	if run.State == RunLaunchIntended {
		revision++
	}
	var notice InboxID
	if uncertain {
		notice = InboxID(run.ClaimID)
	}
	return revision, notice
}

func (l *Local) finishCardRun(owner project.ID, taskID TaskID, run RunID, startedRevision uint64, crashed bool, uncertain InboxID) error {
	if !owner.Valid() || !taskID.Valid() || !run.Valid() || startedRevision == 0 {
		return ErrInvalid
	}
	return cardWriteError(l.db.WriteFromView(func(db store.RecordView) ([]store.Change, []store.NewEvent, error) {
		return l.cardRunWrites(db, owner, taskID, run, startedRevision, crashed, uncertain)
	}))
}

func (l *Local) cardRunWrites(db recordGetter, owner project.ID, taskID TaskID, run RunID, started uint64, crashed bool, uncertain InboxID) ([]store.Change, []store.NewEvent, error) {
	task, _, err := readTask(db, owner, taskID)
	if err != nil {
		return nil, nil, err
	}
	if task.Revision < started {
		return nil, nil, ErrConflict
	}
	namespace, key := cardRunNamespace(owner, taskID), string(run)
	marker, _, err := read(db, namespace, key, decodeCardRun)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return nil, nil, err
	}
	if marker.Finished {
		return nil, nil, nil
	}
	reported := marker.ReportRevision > started && task.Status != StatusRunning
	failCard := (!reported || crashed) && task.Revision == max(marker.ReportRevision, started)
	marker.Finished = true
	markerWrite, event := deliveryWrite(namespace, key, marker)
	changes := []store.Change{markerWrite}
	var audit *store.NewEvent
	if !failCard && uncertain == "" {
		return changes, []store.NewEvent{event}, nil
	}
	summary := "Skill run ended without a terminal task report."
	if crashed {
		summary = "Skill run crashed."
	}
	id, action := uncertain, "Verify that the process has stopped, then use shipit task decision release-claim."
	if uncertain == "" {
		id, action = InboxID(newID()), "Inspect the run, then move the card to queued to retry."
	} else {
		summary = "Skill run was interrupted; its process may still be running."
	}
	at := task.UpdatedAt
	if failCard {
		if task.Revision == ^uint64(0) {
			return nil, nil, ErrConflict
		}
		mutation := l.cardMutation(task, nil, task.Phase, StatusFailed, "task.run_failed", "shipit", summary, run)
		change, _ := deliveryWrite(taskNamespace(owner), string(taskID), mutation.Task)
		data, _ := json.Marshal(mutation.Audit)
		changes = append(changes, change)
		audit = &store.NewEvent{Namespace: auditNamespace, Data: data}
		at = mutation.Task.UpdatedAt
	}
	entry := InboxEntry{ID: id, ProjectID: owner, Revision: 1, CreatedAt: at, UpdatedAt: at,
		InboxDraft: InboxDraft{Kind: InboxInterruptedRun, TaskID: taskID, Message: summary, ActionHint: action,
			Provenance: Provenance{Source: SourceUnknown, Author: "shipit", Reference: string(run)},
		}}
	change, event, err := inboxWrite(entry, "inbox.created")
	events := []store.NewEvent{event}
	if audit != nil {
		events = append(events, *audit)
	}
	return append(changes, change), events, err
}
