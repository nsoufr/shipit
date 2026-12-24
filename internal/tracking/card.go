package tracking

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"
	"unicode/utf8"

	"github.com/contribyard/shipit/internal/flow"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
)

const (
	CardMoved      = "task.moved"
	CardReported   = "task.reported"
	autopilotActor = "shipit-autopilot"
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
	if !ValidInboxActor(u.Actor) || !flow.ValidName(string(u.Status)) ||
		len(u.Summary) > maxDecisionNote || !utf8.ValidString(u.Summary) || u.RunID != "" && !u.RunID.Valid() {
		return false
	}
	if !report {
		return flow.ValidName(string(u.Phase)) && u.DestinationStatus == "" && u.RunID == ""
	}
	return validText(u.Summary, "") && (u.Phase == "" || flow.ValidName(string(u.Phase))) &&
		(u.DestinationStatus == "" || u.Phase != "" && flow.ValidName(string(u.DestinationStatus)))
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
	at := l.now().UTC()
	var result CardReceipt
	err := l.db.WriteFromView(func(db store.RecordView) ([]store.Change, []store.NewEvent, error) {
		var changes []store.Change
		var err error
		result, changes, err = prepareCardUpdate(db, view, taskID, revision, input, report, at)
		if err != nil {
			return nil, nil, err
		}
		change, encodeErr := trackingChange(taskNamespace(result.Task.ProjectID), string(result.Task.ID), result.Task)
		changes, events, auditErr := trackingBatch(append(changes, change), result.Audit)
		return changes, events, errors.Join(encodeErr, auditErr)
	})
	if err != nil {
		return CardReceipt{}, cardWriteError(err)
	}
	return result, nil
}

func prepareCardUpdate(db store.RecordView, view FlowView, taskID TaskID, revision uint64,
	input CardUpdate, report bool, at time.Time) (CardReceipt, []store.Change, error) {
	owner := view.ProjectID
	task, err := readWorkflowTask(db, owner, taskID, revision)
	if err != nil {
		return CardReceipt{}, nil, err
	}
	view, err = readEffectiveFlow(db, view)
	if err != nil {
		return CardReceipt{}, nil, err
	}
	phase := input.Phase
	if phase == "" {
		phase = task.Phase
	}
	originAllowed := view.Definition.AllowsStatus(string(task.Phase), string(input.Status)) ||
		!slices.Contains(view.Definition.Names(), string(task.Phase)) && flow.ValidStatus(string(input.Status))
	targetAllowed := view.Definition.AllowsStatus(string(phase), string(input.TargetStatus())) ||
		input.Phase == "" && originAllowed
	if !targetAllowed || report && !originAllowed {
		return CardReceipt{}, nil, ErrInvalid
	}
	kind := CardMoved
	if report {
		kind = CardReported
	}
	mutation := cardPosition(task, phase, input.TargetStatus(), kind, input.Actor, input.Summary, input.RunID, at)
	mutation.Task.Retry, mutation.Task.PrerequisiteWait, mutation.Task.FailedRuns = AutopilotRetry{}, "", RunCount{}
	if report {
		mutation.Audit.ReportedStatus = input.Status
	}
	var changes []store.Change
	if input.RunID != "" {
		run, marker, err := readCardRun(db, owner, taskID, input.RunID)
		if err != nil {
			return CardReceipt{}, nil, err
		}
		if started, err := run.hasStarted(db); err != nil || !started {
			return CardReceipt{}, nil, errors.Join(ErrConflict, err)
		}
		marker.ReportRevision = mutation.Task.Revision
		marker.TerminalReport = marker.TerminalReport || input.Status != StatusRunning || input.TargetStatus() != StatusRunning
		changes = append(changes, cardRunChange(cardRunNamespace(owner, taskID), string(input.RunID), marker))
	}
	return mutation, changes, nil
}

// readCardRun reads a run that may still write to a card once it has started.
// It refuses, with ErrConflict, a daemon run of another card, one without a
// launch or one that ended. An ID that names no daemon run has no Skill.
func readCardRun(db recordGetter, owner project.ID, task TaskID, id RunID) (Run, cardRun, error) {
	run, _, err := readRun(db, owner, id)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return Run{}, cardRun{}, err
	}
	if run.Skill != "" && (run.TaskID != task || run.State != RunLaunchIntended) {
		return Run{}, cardRun{}, ErrConflict
	}
	marker, _, err := read(db, cardRunNamespace(owner, task), string(id), decodeCardRun)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return Run{}, cardRun{}, err
	}
	if marker.Finished {
		return Run{}, cardRun{}, ErrConflict
	}
	return run, marker, nil
}

// hasStarted reports whether a launched run started. Only a managed session
// confirms its start separately from its launch.
func (r Run) hasStarted(db recordGetter) (bool, error) {
	if !r.Interactive {
		return true, nil
	}
	row, err := readHarnessRow(db, r.ProjectID, r.ID)
	return row.InteractiveStarted, err
}

// onlyEditedSince reports whether only content edits followed a revision at
// which a run was running the card.
func (t Task) onlyEditedSince(running uint64) bool {
	return t.Revision == running || t.Status == StatusRunning && t.RunContentEdits == (runContentEdits{From: running, Through: t.Revision})
}

func cardPosition(task Task, phase Phase, status Status, kind, actor, summary string, run RunID, at time.Time) CardReceipt {
	event := workflowAudit(task, kind)
	event.Actor, event.Summary, event.RunID = actor, summary, run
	if task.Phase != phase || task.Status != status {
		task.FlowCard = true
		task.Stopped = false
		task.FailedRuns = RunCount{}
		task.BuildDecisionVersion = 0
		task.InvestigationFailure = ""
	}
	task.Phase, task.Status = phase, status
	task.RunContentEdits = runContentEdits{}
	task.Revision++
	if !at.Before(task.UpdatedAt) {
		task.UpdatedAt = at
	}
	event.Phase, event.Status, event.PR = phase, status, task.PR
	event.Revision, event.At = task.Revision, task.UpdatedAt
	return CardReceipt{task, event}
}

func cardWriteError(err error) error {
	if errors.Is(err, store.ErrConflict) {
		return ErrConflict
	}
	return err
}

type cardRun struct {
	TerminalReport  bool   `json:"terminal_report,omitempty"`
	ReportedFailure bool   `json:"reported_failure,omitempty"`
	ReportRevision  uint64 `json:"report_revision,omitempty"`
	Finished        bool   `json:"finished,omitempty"`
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
	if run.Interactive {
		row, err := l.GetHarnessExecution(run.ProjectID, run.ID)
		if err != nil {
			return err
		}
		if row.InteractiveStarted {
			revision++
		}
	}
	return l.finishCardRun(run.ProjectID, run.TaskID, run.ID, revision, true, notice)
}

func autopilotCompletionSubject(run Run, uncertain bool) (uint64, InboxID) {
	revision := run.TaskRevision
	if run.State == RunLaunchIntended && !run.Interactive {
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
		return l.cardRunWrites(db, owner, taskID, run, startedRevision, crashed, uncertain, cardExitPolicy{})
	}))
}

type cardExitPolicy struct {
	// Known process exits honor terminal skill reports even if the process later crashes.
	knownExit bool
	phase     Phase
	retry     retryPolicy
}

func (l *Local) cardRunWrites(db recordGetter, owner project.ID, taskID TaskID, run RunID, started uint64, crashed bool, uncertain InboxID, policy cardExitPolicy) ([]store.Change, []store.NewEvent, error) {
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
	reported := marker.ReportRevision > started && (marker.TerminalReport || marker.ReportedFailure || task.Status != StatusRunning)
	runRevision := max(marker.ReportRevision, started)
	// Recovery, which has no phase policy, leaves a card edited after the
	// run's final report to whoever works on it now.
	unchanged := task.Revision == runRevision || (policy.phase != "" || !reported) && task.onlyEditedSince(runRevision)
	failCard := (!reported || crashed && !policy.knownExit) && unchanged &&
		(policy.phase == "" || task.Phase == policy.phase)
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
	if failCard && task.Revision == ^uint64(0) {
		return nil, nil, ErrConflict
	}
	at := task.UpdatedAt
	actor := "shipit"
	if failCard && policy.retry.Retries > 0 {
		attempt := task.Retry.Attempt + 1
		actor = autopilotActor
		if attempt <= policy.retry.Retries {
			now := l.now().UTC()
			next := now.Add(min(24*time.Hour, time.Duration(policy.retry.BackoffNanos)<<(attempt-1)))
			mutation := cardPosition(task, task.Phase, StatusQueued, "task.retry_scheduled", actor,
				fmt.Sprintf("%s Run %d of %d failed. Retry at %s.", summary, attempt, policy.retry.Retries+1, next.Format(time.RFC3339)), run, now)
			mutation.Task.Retry = AutopilotRetry{Attempt: attempt, Limit: policy.retry.Retries, NotBefore: next}
			change, _ := deliveryWrite(taskNamespace(owner), string(taskID), mutation.Task)
			return trackingBatch(append(changes, change), mutation.Audit)
		}
		summary += fmt.Sprintf(" Autopilot stopped after %d runs.", attempt)
	}
	id, action := uncertain, "Verify that the process has stopped, then use shipit task decision release-claim."
	if uncertain == "" {
		id, action = InboxID(newID()), "Inspect the run, then move the card to queued to retry."
	} else {
		summary = "Skill run was interrupted; its process may still be running."
	}
	if failCard {
		view, err := readEffectiveFlow(db, FlowView{ProjectID: owner})
		if err != nil {
			return nil, nil, err
		}
		failCard = len(view.Definition.Phases) == 0 || view.Definition.AllowsStatus(string(task.Phase), string(StatusFailed))
	}
	if failCard {
		mutation := cardPosition(task, task.Phase, StatusFailed, "task.run_failed", actor, summary, run, l.now().UTC())
		mutation.Task.Retry = AutopilotRetry{}
		if policy.retry != (retryPolicy{}) {
			// The series ended after process failures: exhausted, or with
			// retries disabled. Keep its count until the card moves.
			limit := policy.retry.Retries + 1
			mutation.Task.FailedRuns = RunCount{Runs: min(task.Retry.Attempt+1, limit), Limit: limit}
		}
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
