package tracking

import (
	"context"
	json "encoding/json/v2"
	"errors"
	"slices"
	"time"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/flow"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
)

const tadActiveAttempts = "tad.active_attempts"

func tadAttempts(owner project.ID) string { return "tad.attempts." + string(owner) }

func readTADAttempt(db recordGetter, owner project.ID, id RunID) (TADAttempt, error) {
	attempt, _, err := read(db, tadAttempts(owner), string(id), func(_, key string, raw []byte) (TADAttempt, error) {
		var attempt TADAttempt
		if json.Unmarshal(raw, &attempt, inboxDecodeOptions) != nil ||
			!attempt.valid() || string(attempt.RunID) != key || attempt.Repository.ProjectID != owner {
			return TADAttempt{}, store.ErrCorrupt
		}
		return attempt, nil
	})
	return attempt, err
}

func tadExecutionGap(plan TADPlan, delivery deliveryProof) string {
	switch {
	case len(plan.Checks) == 0:
		return "Publish a reviewed plan with executable checks to enable native monitoring."
	case plan.Capability != TADShellCapability:
		return "Publish a reviewed plan with a supported monitoring capability."
	}
	for _, check := range plan.Checks {
		if !slices.Contains(delivery.services, check.Service) || len(delivery.targets) != 0 &&
			!slices.ContainsFunc(delivery.targets, func(target DeliveryTarget) bool {
				return target.Service == check.Service && target.Environment == plan.Environment && target.State == DeliveryDeployed
			}) {
			return "A reviewed check names a service outside the accepted deployment evidence."
		}
	}
	return ""
}

// currentTAD rechecks the current subject, including exact released (or QA/PR)
// provenance, even if the schedule materialization has not yet caught up.
func currentTAD(db recordGetter, task Task, s TADSchedule, plan TADPlan) (bool, error) {
	active, err := db.Get(tadActive, buildIndexKey(task.ProjectID, task.ID))
	if err != nil || string(active) != s.ID || len(s.Gaps) != 0 || plan.Version == 0 {
		return false, err
	}
	head, err := readTADPlanHead(db, task.ProjectID, task.ID)
	if err != nil || head.Version != s.PlanVersion {
		return false, err
	}
	source, err := readTADSource(db, task)
	if err != nil || !head.matches(task, source) {
		return false, err
	}
	receipt, delivery, err := readTADDelivery(db, task)
	return err == nil && receipt.Attempt == s.Attempt && delivery.State == DeliveryDeployed &&
		tadExecutionGap(plan, delivery) == "", err
}

func tadReady(job TADJob, now time.Time) bool {
	return (job.State == TADScheduled || job.State == TADRequested) && !job.Intent.After(now)
}

func (r *Reservations) BeginTAD(owner project.ID, taskID TaskID, id string, window int, route config.Route) (TADAttempt, error) {
	if !owner.Valid() || !taskID.Valid() || !ValidTADWindow(id, window) || !validTADRoute(route) {
		return TADAttempt{}, ErrInvalid
	}
	limits, err := r.limits(owner)
	if err != nil {
		return TADAttempt{}, err
	}
	var attempt TADAttempt
	now := r.local.now().UTC()
	err = r.local.db.WriteFromView(func(view store.RecordView) ([]store.Change, []store.NewEvent, error) {
		task, _, err := readTask(view, owner, taskID)
		if err != nil {
			return nil, nil, err
		}
		_, definition := r.settings.Flow(owner)
		replaced, err := legacyPhaseReplaced(view, definition, owner, PhaseTAD)
		if err != nil || replaced {
			return nil, nil, errors.Join(ErrConflict, err)
		}
		control, _, err := readProjectExecution(view, owner)
		if err != nil || control.State != ExecutionEnabled || task.Stopped {
			return nil, nil, errors.Join(ErrConflict, err)
		}
		schedule, plan, err := readTADSchedule(view, owner, taskID, id)
		if err != nil || window > len(schedule.Jobs) {
			return nil, nil, errors.Join(ErrConflict, err)
		}
		job := schedule.Jobs[window-1]
		if !tadReady(job, now) {
			return nil, nil, ErrConflict
		}
		repository, _, err := read(view, projectRepositoryNamespace, string(owner), decodeProjectRepository)
		if err != nil {
			return nil, nil, err
		}
		current, err := currentTAD(view, task, schedule, plan)
		if err != nil || !current {
			return nil, nil, errors.Join(ErrConflict, err)
		}
		active, err := view.Get(tadActiveAttempts, buildIndexKey(owner, taskID))
		if err != nil || active != nil {
			return nil, nil, errors.Join(ErrConflict, err)
		}
		held, err := readNativeSession(view, owner, taskID)
		if err != nil || held != nil && held.Held() {
			return nil, nil, errors.Join(ErrConflict, err)
		}
		admission, err := readReservationAdmission(view, control, task, nil, limits)
		if err != nil {
			return nil, nil, err
		}
		at := laterTime(laterTime(now, task.UpdatedAt), laterTime(admission.head.UpdatedAt, control.UpdatedAt))
		if !validTADTime(at) {
			return nil, nil, ErrInvalid
		}
		claim := Reservation{ID: ClaimID(newID()), ProjectID: owner, TaskID: taskID, TaskRevision: task.Revision, Revision: 1, ReservedAt: at, TAD: true}
		run := Run{ID: runIDForClaim(claim.ID), ProjectID: owner, TaskID: taskID, ClaimID: claim.ID,
			TaskRevision: task.Revision, Phase: task.Phase, Plan: task.Plan, PR: task.PR, DecisionVersion: task.DecisionVersion,
			BuildDecisionVersion: task.BuildDecisionVersion, LastInvestigationRetry: task.LastInvestigationRetry,
			State: RunPrepared, Revision: 1, CreatedAt: at, TAD: true}
		head := admission.head
		head.Active++
		head.Generation++
		head.UpdatedAt = at
		rows, audit, err := reservationWrite(head, claim, admission.priorHead == nil)
		attempt = TADAttempt{RunID: run.ID, ScheduleID: id, Window: window, Revision: job.Revision, Decision: job.Decision,
			DueAt: job.Due, IntentAt: job.Intent, Repository: repository, Route: route, Control: control.Revision, ReservedAt: at}
		job.Run, job.State = run.ID, TADAttempted
		schedule.Jobs[window-1] = job
		batch := tadBatch{changes: rows, events: []store.NewEvent{audit}}
		batch.add(tadSchedules(owner, taskID), id, schedule)
		batch.add(tadAttempts(owner), string(run.ID), attempt)
		batch.changes = append(batch.changes,
			store.Change{Namespace: tadActiveAttempts, Key: buildIndexKey(owner, taskID), Value: []byte(run.ID)},
			store.Change{Namespace: runBindingNamespace(owner), Key: string(claim.ID), Value: []byte(run.ID)})
		change, event := deliveryWrite(runNamespace(owner), string(run.ID), runRecord{Kind: run.State, Run: run})
		event.Namespace = runAuditNamespace
		return append(batch.changes, change), append(batch.events, event), err
	})
	if err != nil {
		return TADAttempt{}, err
	}
	return attempt, nil
}

func checkTADLaunch(db recordGetter, binding runClaimObservation, run Run, resources RunResources, launch *harnessLaunchSpec) (TADAttempt, error) {
	replaced, err := legacyPhaseReplaced(db, flow.Definition{}, run.ProjectID, PhaseTAD)
	if err != nil || replaced {
		return TADAttempt{}, errors.Join(ErrConflict, err)
	}
	attempt, err := readTADAttempt(db, run.ProjectID, run.ID)
	if err != nil {
		return TADAttempt{}, err
	}
	schedule, plan, err := readTADSchedule(db, run.ProjectID, run.TaskID, attempt.ScheduleID)
	if err != nil {
		return TADAttempt{}, err
	}
	active, err := db.Get(tadActiveAttempts, buildIndexKey(run.ProjectID, run.TaskID))
	if err != nil || string(active) != string(run.ID) ||
		launch == nil || launch.adapter != attempt.adapter() || attempt.Outcome != "" ||
		binding.control.State != ExecutionEnabled || binding.control.Revision != attempt.Control ||
		attempt.Window > len(schedule.Jobs) || !attempt.matches(schedule, attempt.Window) ||
		resources.Commit != schedule.Subject.MergedRevision || resources.CommonDir != attempt.Repository.CommonDir {
		return TADAttempt{}, ErrConflict
	}
	current, err := currentTAD(db, binding.task, schedule, plan)
	held, nativeErr := readNativeSession(db, run.ProjectID, run.TaskID)
	if !current || held != nil && held.Held() || nativeErr != nil || err != nil {
		return TADAttempt{}, errors.Join(ErrConflict, err, nativeErr)
	}
	return attempt, nil
}

// VisitTADReady scans bounded pages of genuine receipt keys. A busy task
// does not preclude visiting another ready task in the same project.
func (l *Local) VisitTADReady(ctx context.Context, visit func(TADView) error) error {
	for after := ""; ctx.Err() == nil; {
		rows, err := l.db.Scan(taskDelivery, after, MaxPageSize)
		if err != nil || len(rows) == 0 {
			return err
		}
		for _, row := range rows {
			owner, task, ok := splitTADReceiptKey(row.Key)
			if !ok {
				return store.ErrCorrupt
			}
			view, err := l.InspectTAD(owner, task, "")
			if err != nil {
				return err
			}
			if view.Schedule != nil && view.BlockedReason == "" && view.ExecutionGap == "" {
				now := l.now().UTC()
				if slices.ContainsFunc(view.Schedule.Jobs, func(job TADJob) bool { return tadReady(job, now) }) {
					if err := visit(view); err != nil {
						return err
					}
				}
			}
			after = row.Key
		}
	}
	return ctx.Err()
}
