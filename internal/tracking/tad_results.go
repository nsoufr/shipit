package tracking

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"math"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
)

const tadDefects = "tad.defects"
const tadCleanup = "tad.cleanup"
const tadActor = "Shipit monitoring"

type tadDefectLink struct {
	Task   TaskID  `json:"task_id"`
	Notice InboxID `json:"inbox_id"`
}

func tadDefectKey(schedule TADSchedule, plan TADPlan, check TADCheck) string {
	parts := []string{string(schedule.Subject.Owner), string(schedule.Subject.Task), schedule.DeploymentID,
		plan.Environment, check.Service, check.ID, check.Command, check.Expected, check.Defect}
	raw, _ := json.Marshal(parts)
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:])
}

func (b *tadBatch) linkTADDefect(view store.RecordView, schedule TADSchedule, plan TADPlan, attempt TADAttempt, check TADCheck) (TaskID, error) {
	key := tadDefectKey(schedule, plan, check)
	link, err := deliveryRecord[tadDefectLink](view, tadDefects, key)
	if err != nil {
		return "", err
	}
	owner := schedule.Subject.Owner
	if link != (tadDefectLink{}) {
		task, _, taskErr := readTask(view, owner, link.Task)
		entry, _, inboxErr := read(view, inboxNamespace(owner), string(link.Notice), decodeInboxEntry)
		if taskErr != nil || inboxErr != nil || entry.Kind != InboxDefect || entry.TaskID != task.ID ||
			entry.Provenance.Reference != key {
			return "", store.ErrCorrupt
		}
		return task.ID, nil
	}
	title := "Production regression in " + check.ID
	report := fmt.Sprintf("Monitoring reproduced a regression for delivered task %s, deployment %q (%s), environment %q, service %q.\n"+
		"Check %q: expected %q, observed the approved defect signature %q.\n"+
		"Evidence: TAD schedule %s, window %d, run %s, observed at %s.",
		schedule.Subject.Task, schedule.DeploymentID, schedule.Subject.MergedRevision, plan.Environment, check.Service,
		check.ID, check.Expected, check.Defect, schedule.ID, attempt.Window, attempt.RunID, attempt.ObservedAt)
	task, audit := newTaskRecord(owner, NewTask{Title: title, OriginalReport: report}, Task{Phase: PhaseBacklog, Status: StatusQueued}, "task.created", attempt.FinishedAt)
	taskRow, _ := json.Marshal(task)
	auditRow, _ := json.Marshal(audit)
	b.changes = append(b.changes, store.Change{Namespace: taskNamespace(owner), Key: string(task.ID), Value: taskRow})
	b.events = append(b.events, store.NewEvent{Namespace: auditNamespace, Data: auditRow})
	entry := InboxEntry{ID: InboxID(newID()), ProjectID: owner, Revision: 1, CreatedAt: attempt.FinishedAt, UpdatedAt: attempt.FinishedAt,
		InboxDraft: InboxDraft{Kind: InboxDefect, TaskID: task.ID, Message: title + ". " + report,
			ActionHint: "Inspect the linked Backlog task and the delivered task's monitoring evidence before deciding on remediation.",
			Provenance: Provenance{Source: SourceUnknown, Author: tadActor, Reference: key}}}
	b.add(tadDefects, key, tadDefectLink{Task: task.ID, Notice: entry.ID})
	return task.ID, b.inbox(entry, "inbox.created")
}

func (b *tadBatch) evaluateTAD(view store.RecordView, schedule TADSchedule, plan TADPlan, attempt *TADAttempt, current bool) error {
	known, defects := 0, 0
	for i := range attempt.Readings {
		observation := &attempt.Readings[i]
		check := plan.Checks[i]
		switch actual := observation.Reading; {
		case actual == nil:
			observation.Outcome = TADInconclusive
		case actual.Deployment != schedule.DeploymentID || actual.Revision != schedule.Subject.MergedRevision ||
			actual.Environment != plan.Environment || actual.Service != check.Service:
			observation.Outcome, observation.Reason = TADInconclusive, "The tool observed a different deployment or scope."
		case actual.Value == check.Expected:
			observation.Outcome = TADPassed
			known++
		case actual.Value == check.Defect:
			observation.Outcome = TADDefect
			defects++
			known++
			if current {
				task, err := b.linkTADDefect(view, schedule, plan, *attempt, check)
				if err != nil {
					return err
				}
				observation.DefectTask = task
			}
		default:
			observation.Outcome, observation.Reason = TADInconclusive, "The observed value did not match either reviewed signature."
		}
	}
	switch {
	case !current:
		attempt.Outcome, attempt.Reason = TADHistorical, "Monitoring authority changed before the result was published."
	case known == 0:
		attempt.Outcome = TADInconclusive
	case known < len(plan.Checks):
		attempt.Outcome = TADPartial
	case defects > 0:
		attempt.Outcome = TADDefect
	default:
		attempt.Outcome = TADPassed
	}
	return nil
}

func validateTADReadings(plan TADPlan, readings []TADObservation) bool {
	if len(readings) != len(plan.Checks) {
		return false
	}
	seen := make(map[string]bool)
	for i, reading := range readings {
		if reading.Check != plan.Checks[i].ID || reading.Outcome != "" || reading.DefectTask != "" ||
			!validInboxText(reading.Reason, 256, false) || (reading.Reading == nil && reading.Reason == "") {
			return false
		}
		if reading.ToolID != "" {
			if !tadLine(reading.ToolID, 128) || seen[reading.ToolID] {
				return false
			}
			seen[reading.ToolID] = true
		}
		if reading.Reading != nil && (reading.ToolID == "" || reading.Reason != "" || !reading.Reading.Valid()) {
			return false
		}
	}
	return true
}

// FinishTAD records the trusted runtime's normalization of a managed run.
// A completed write can be replayed without creating another defect or inbox.
func (l *Local) FinishTAD(owner project.ID, id RunID, reason string, readings []TADObservation) error {
	return l.db.WriteFromView(func(view store.RecordView) ([]store.Change, []store.NewEvent, error) {
		run, binding, err := readRun(view, owner, id)
		if err != nil || !run.TAD {
			return nil, nil, errors.Join(ErrConflict, err)
		}
		attempt, err := readTADAttempt(view, owner, id)
		if err != nil || attempt.Outcome != "" {
			return nil, nil, err
		}
		schedule, plan, err := readTADSchedule(view, owner, run.TaskID, attempt.ScheduleID)
		if err != nil || attempt.Window > len(schedule.Jobs) || !attempt.matches(schedule, attempt.Window) {
			return nil, nil, errors.Join(store.ErrCorrupt, err)
		}
		key := buildIndexKey(owner, run.TaskID)
		index, err := view.Get(tadActiveAttempts, key)
		if err != nil || string(index) != string(id) {
			return nil, nil, errors.Join(store.ErrCorrupt, err)
		}
		now, err := l.executionMutationTime(attempt.ReservedAt)
		if err != nil || !validInboxText(reason, 512, false) {
			return nil, nil, errors.Join(ErrInvalid, err)
		}
		batch := tadBatch{}
		var batchErr error
		attempt.Outcome, attempt.Reason, attempt.FinishedAt = TADInconclusive, reason, now
		if run.State == RunPrepared {
			head := binding.head
			if len(readings) != 0 || binding.claim.Revision != 1 || head.Generation == math.MaxUint64 {
				return nil, nil, ErrConflict
			}
			head, claim := releaseReservation(head, binding.claim, laterTime(now, head.UpdatedAt), tadActor)
			rows, audit, err := reservationWrite(head, claim, false)
			batchErr = err
			batch.changes, batch.events = rows, []store.NewEvent{audit}
		} else {
			execution, err := readHarnessExecution(view, run, binding.claim)
			if err != nil {
				return nil, nil, err
			}
			if !execution.CapacityReleased {
				if len(readings) != 0 {
					return nil, nil, ErrConflict
				}
				attempt.Outcome, attempt.FinishedAt = TADUncertain, execution.FinishedAt
			} else {
				attempt.FinishedAt = execution.FinishedAt
			}
			if execution.Completion != nil && execution.Completion.Stdout.Artifact != nil {
				a := execution.Completion.Stdout.Artifact
				attempt.Evidence = &InboxArtifactRef{ID: a.ID, Version: a.Version}
			}
			if len(readings) != 0 {
				if !execution.CapacityReleased || execution.Completion.Outcome != HarnessSucceeded || attempt.Evidence == nil ||
					execution.Completion.Stdout.Truncated || execution.Completion.Stdout.Redacted || !validateTADReadings(plan, readings) {
					return nil, nil, ErrConflict
				}
				current, err := currentTAD(view, binding.task, schedule, plan)
				if err != nil {
					return nil, nil, err
				}
				for _, reading := range readings {
					if reading.ToolID != "" {
						attempt.ObservedAt = execution.FinishedAt
						break
					}
				}
				attempt.Readings = append([]TADObservation(nil), readings...)
				if err := batch.evaluateTAD(view, schedule, plan, &attempt, current &&
					binding.control.State == ExecutionEnabled && binding.control.Revision == attempt.Control); err != nil {
					return nil, nil, err
				}
			}
		}
		batch.add(tadAttempts(owner), string(id), attempt)
		if attempt.Outcome != TADUncertain {
			batch.changes = append(batch.changes, store.Change{Namespace: tadActiveAttempts, Key: key, Delete: true})
			bundle, err := readRunResources(view, owner, id)
			if err != nil && !errors.Is(err, ErrNotFound) {
				return nil, nil, err
			}
			if err == nil && bundle.State != ResourcesReleased {
				batch.changes = append(batch.changes, store.Change{Namespace: tadCleanup, Key: string(id), Value: []byte(owner)})
			}
		}
		if attempt.Outcome == TADInconclusive || attempt.Outcome == TADPartial || attempt.Outcome == TADUncertain {
			entry := InboxEntry{ID: InboxID(newID()), ProjectID: owner, Revision: 1, CreatedAt: now, UpdatedAt: now,
				InboxDraft: InboxDraft{Kind: InboxIntegrationFailure, TaskID: run.TaskID,
					Message:    fmt.Sprintf("Monitoring run %s ended with %s. %s", id, attempt.Outcome, attempt.Reason),
					ActionHint: "Inspect the exact attempt and retained evidence. Review capability and authority before publishing another plan.",
					Provenance: Provenance{Source: SourceUnknown, Author: tadActor, Reference: string(id)}}}
			batchErr = errors.Join(batchErr, batch.inbox(entry, "inbox.created"))
		}
		return batch.changes, batch.events, batchErr
	})
}

func (l *Local) InspectTADRun(owner project.ID, id RunID) (TADView, error) {
	run, runErr := l.GetRun(owner, id)
	attempt, attemptErr := readTADAttempt(l.db, owner, id)
	if runErr != nil || attemptErr != nil || !run.TAD {
		return TADView{}, errors.Join(ErrConflict, runErr, attemptErr)
	}
	return l.InspectTAD(owner, run.TaskID, attempt.ScheduleID)
}

func (l *Local) VisitPendingTAD(ctx context.Context, visit func(project.ID, RunID) error) error {
	for after := ""; ctx.Err() == nil; {
		rows, err := l.db.Scan(tadActiveAttempts, after, MaxPageSize)
		if err != nil || len(rows) == 0 {
			return err
		}
		for _, row := range rows {
			owner, _, ok := splitTADReceiptKey(row.Key)
			run := RunID(row.Value)
			if !ok || !run.Valid() {
				return store.ErrCorrupt
			}
			if err := visit(owner, run); err != nil {
				return err
			}
			after = row.Key
		}
	}
	return ctx.Err()
}

// ClearTADCleanup records positive removal of this exact managed workspace.
func (l *Local) ClearTADCleanup(owner project.ID, id RunID) error {
	return l.db.WriteFromView(func(view store.RecordView) ([]store.Change, []store.NewEvent, error) {
		record, err := view.Get(tadCleanup, string(id))
		if err != nil || record == nil {
			return nil, nil, err
		}
		bundle, err := readRunResources(view, owner, id)
		if err != nil || string(record) != string(owner) || bundle.State != ResourcesReleased {
			return nil, nil, errors.Join(ErrConflict, err)
		}
		return []store.Change{{Namespace: tadCleanup, Key: string(id), Delete: true}},
			[]store.NewEvent{{Namespace: tadCleanup, Data: []byte(id)}}, nil
	})
}

func (l *Local) VisitTADCleanup(ctx context.Context, visit func(project.ID, RunID) error) error {
	for after := ""; ctx.Err() == nil; {
		rows, err := l.db.Scan(tadCleanup, after, MaxPageSize)
		if err != nil || len(rows) == 0 {
			return err
		}
		for _, row := range rows {
			owner, run := project.ID(row.Value), RunID(row.Key)
			if !owner.Valid() || !run.Valid() {
				return store.ErrCorrupt
			}
			if err := visit(owner, run); err != nil {
				return err
			}
			after = row.Key
		}
	}
	return ctx.Err()
}
