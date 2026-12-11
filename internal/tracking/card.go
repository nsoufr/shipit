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
	if !owner.Valid() || !taskID.Valid() || !run.Valid() || startedRevision == 0 {
		return ErrInvalid
	}
	task, previous, err := l.readTask(owner, taskID)
	if err != nil {
		return err
	}
	if task.Revision < startedRevision {
		return ErrConflict
	}
	namespace, key := cardRunNamespace(owner, taskID), string(run)
	marker, raw, err := read(l.db, namespace, key, decodeCardRun)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return err
	}
	if marker.Finished {
		return nil
	}
	reported := marker.ReportRevision > startedRevision
	current := max(marker.ReportRevision, startedRevision)
	marker.Finished = true
	conditions := []store.Condition{{Namespace: namespace, Key: key, Expected: raw}}
	changes := []store.Change{cardRunChange(namespace, key, marker)}
	if reported && !crashed || task.Revision != current {
		return cardWriteError(l.db.WriteIf(conditions, changes, []store.NewEvent{{Namespace: namespace, Data: changes[0].Value}}))
	}
	if task.Revision == ^uint64(0) {
		return ErrConflict
	}
	summary := "Skill run ended without a task report."
	if crashed {
		summary = "Skill run crashed."
	}
	mutation := l.cardMutation(task, previous, task.Phase, StatusFailed, "task.run_failed", "shipit", summary, run)
	entry := InboxEntry{ID: InboxID(newID()), ProjectID: owner, Revision: 1,
		CreatedAt: mutation.Task.UpdatedAt, UpdatedAt: mutation.Task.UpdatedAt, InboxDraft: InboxDraft{
			Kind: InboxInterruptedRun, TaskID: taskID, Message: summary,
			Provenance: Provenance{Source: SourceUnknown, Author: "shipit", Reference: string(run)},
			ActionHint: "Inspect the run, then move the card to queued to retry.",
		}}
	change, event, err := inboxWrite(entry, "inbox.created")
	if err != nil {
		return err
	}
	conditions = append(conditions, store.Condition{Namespace: change.Namespace, Key: change.Key})
	changes = append(changes, change)
	_, err = l.commitCard(mutation, conditions, changes, []store.NewEvent{event})
	return err
}
