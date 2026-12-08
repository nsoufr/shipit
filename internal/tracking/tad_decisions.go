package tracking

import (
	json "encoding/json/v2"
	"errors"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
)

func splitTADReceiptKey(key string) (project.ID, TaskID, bool) {
	owner, task, _ := strings.Cut(key, "/")
	return project.ID(owner), TaskID(task), project.ID(owner).Valid() && TaskID(task).Valid()
}

func (l *Local) InspectTAD(owner project.ID, id TaskID, scheduleID string) (TADView, error) {
	if !owner.Valid() || !id.Valid() || scheduleID != "" && !validID(scheduleID) {
		return TADView{}, ErrInvalid
	}
	var result TADView
	err := l.db.ReadRecords(func(view store.RecordView) error {
		task, _, err := readTask(view, owner, id)
		if err != nil {
			return err
		}
		head, err := readTADPlanHead(view, owner, id)
		if err != nil {
			return err
		}
		source, err := readTADSource(view, task)
		if err != nil {
			return err
		}
		active, err := readTADActive(view, owner, id)
		if err != nil {
			return err
		}
		schedule := active
		plan := head
		if scheduleID != "" {
			schedule, plan, err = readTADSchedule(view, owner, id, scheduleID)
			if err != nil {
				return err
			}
		}
		control, _, err := readProjectExecution(view, owner)
		if err != nil {
			return err
		}
		receipt, delivery, err := readTADDelivery(view, task)
		if err != nil {
			return err
		}
		result = TADView{ProjectID: owner, TaskID: id, TaskRevision: task.Revision, PlanVersion: head.Version, Source: source}
		if plan.Version != 0 {
			result.Plan = &plan
		}
		if schedule.ID != "" {
			result.Schedule = &schedule
			for i, job := range schedule.Jobs {
				if job.State != TADAttempted {
					continue
				}
				attempt, err := readTADAttempt(view, owner, job.Run)
				if err != nil || !attempt.matches(schedule, i+1) {
					return errors.Join(store.ErrCorrupt, err)
				}
				result.Attempts = append(result.Attempts, attempt)
			}
		}
		switch {
		case task.Stopped:
			result.BlockedReason = "Task is stopped."
		case control.State != ExecutionEnabled:
			result.BlockedReason = "Project execution is paused."
		case delivery.State != DeliveryDeployed:
			result.BlockedReason = "Current task subject has no confirmed delivery."
		case schedule.ID == "":
			result.BlockedReason = "Confirmed delivery is awaiting scheduling."
		case schedule.ID != active.ID || schedule.Attempt != receipt.Attempt ||
			schedule.PlanVersion != head.Version || schedule.Source != source ||
			(head.Version != 0 && !head.matches(task, source)):
			result.BlockedReason = "Monitoring schedule is superseded or its source has changed."
		case len(schedule.Gaps) != 0:
			result.BlockedReason = "Monitoring setup is incomplete."
		default:
			result.ExecutionGap = tadExecutionGap(plan, delivery)
		}
		return nil
	})
	return result, err
}

// PublishTADPlan records explicit, structured monitoring intent. The caller
// must obtain the reviewed contents and expected versions from the local user.
func (l *Local) PublishTADPlan(owner project.ID, id TaskID, taskRevision, planVersion uint64, input TADPlanInput,
	cfg config.Config) (TADPlan, error) {
	if !owner.Valid() || !id.Valid() || taskRevision == 0 || planVersion == math.MaxUint64 || !input.Valid() {
		return TADPlan{}, ErrInvalid
	}
	now := l.now().UTC()
	var result TADPlan
	err := l.db.WriteFromView(func(view store.RecordView) ([]store.Change, []store.NewEvent, error) {
		task, _, err := readTask(view, owner, id)
		if err != nil {
			return nil, nil, err
		}
		control, _, err := readProjectExecution(view, owner)
		if err != nil {
			return nil, nil, err
		}
		if control.State != ExecutionEnabled || task.Stopped {
			return nil, nil, ErrTransition
		}
		head, err := readTADPlanHead(view, owner, id)
		if err != nil {
			return nil, nil, err
		}
		source, err := readTADSource(view, task)
		if err != nil {
			return nil, nil, err
		}
		if task.Revision != taskRevision || head.Version != planVersion || source != input.Source {
			return nil, nil, ErrConflict
		}
		if source == (TADSource{}) {
			return nil, nil, ErrTransition
		}
		result = TADPlan{TADPlanInput: input, ProjectID: owner, TaskID: id, Version: planVersion + 1, TaskRevision: taskRevision,
			DecisionVersion: task.DecisionVersion, HeadGeneration: task.PRHeadRevision, PR: task.PR, At: now}
		if !result.Valid() || result.At.Before(head.At) {
			return nil, nil, ErrInvalid
		}
		var batch tadBatch
		batch.add(tadPlans(owner, id), versionKey(result.Version), result)
		batch.add(tadPlanHeads, buildIndexKey(owner, id), result.Version)
		err = batch.reconcile(view, task, result, source, control, cfg.TADOffsets(owner), now, time.Time{})
		return batch.changes, batch.events, err
	})
	if err != nil {
		return TADPlan{}, err
	}
	return result, nil
}

func tadDecisions(owner project.ID, task TaskID, schedule string, window int) string {
	return historyNamespace("tad_decisions", owner, task) + "." + schedule + "." + strconv.Itoa(window)
}

func ValidTADWindow(id string, window int) bool {
	return validID(id) && window >= 1 && window <= 8
}

// DecideTAD changes unsent intent only. A run decision records its actual
// request time separately from the historic due time and creates no result.
func (l *Local) DecideTAD(owner project.ID, id TaskID, scheduleID string, window int, input TADDecisionInput) (TADDecision, error) {
	if !owner.Valid() || !id.Valid() || !ValidTADWindow(scheduleID, window) || !input.Valid() {
		return TADDecision{}, ErrInvalid
	}
	now := l.now().UTC()
	if !validTADTime(now) || input.Action == TADReschedule && !input.At.After(now) {
		return TADDecision{}, ErrInvalid
	}
	var decision TADDecision
	err := l.db.WriteFromView(func(view store.RecordView) ([]store.Change, []store.NewEvent, error) {
		task, _, err := readTask(view, owner, id)
		if err != nil {
			return nil, nil, err
		}
		control, _, err := readProjectExecution(view, owner)
		if err != nil {
			return nil, nil, err
		}
		if control.State != ExecutionEnabled || task.Stopped {
			return nil, nil, ErrTransition
		}
		schedule, err := readTADActive(view, owner, id)
		if err != nil {
			return nil, nil, err
		}
		if schedule.ID != scheduleID || window > len(schedule.Jobs) {
			return nil, nil, ErrConflict
		}
		job := schedule.Jobs[window-1]
		if job.Revision != input.Revision || job.Revision == math.MaxUint64 {
			return nil, nil, ErrConflict
		}
		if job.State != TADMissed || now.Before(job.Intent) {
			return nil, nil, ErrTransition
		}
		plan, err := readTADPlanHead(view, owner, id)
		if err != nil {
			return nil, nil, err
		}
		source, err := readTADSource(view, task)
		if err != nil {
			return nil, nil, err
		}
		receipt, outcome, err := readTADDelivery(view, task)
		if err != nil {
			return nil, nil, err
		}
		if outcome.State != DeliveryDeployed || receipt.Attempt != schedule.Attempt || receipt.Subject != schedule.Subject ||
			receipt.DeploymentID != schedule.DeploymentID || plan.Version != schedule.PlanVersion ||
			source != schedule.Source || !plan.matches(task, source) || len(schedule.Gaps) != 0 {
			return nil, nil, ErrConflict
		}
		var batch tadBatch
		if err := batch.resolveNotice(view, schedule, job, now, input.Actor, "Recorded TAD decision: "+string(input.Action)); err != nil {
			return nil, nil, err
		}
		decision = TADDecision{TADDecisionInput: input, ProjectID: owner, TaskID: id, ScheduleID: scheduleID, Window: window,
			Version: job.Decision + 1, DecidedAt: now, DueAt: job.Due, InboxID: job.Notice}
		switch input.Action {
		case TADRun:
			job.State, job.Intent, decision.IntentAt = TADRequested, now, now
		case TADSkip:
			job.State = TADSkipped
		case TADReschedule:
			job.State, job.Intent, decision.IntentAt = TADScheduled, input.At, input.At
		}
		job.Revision, job.Decision, job.Notice = job.Revision+1, decision.Version, ""
		schedule.Jobs[window-1] = job
		batch.add(tadDecisions(owner, id, scheduleID, window), versionKey(decision.Version), decision)
		batch.add(tadSchedules(owner, id), scheduleID, schedule)
		return batch.changes, batch.events, nil
	})
	if err != nil {
		return TADDecision{}, err
	}
	return decision, nil
}

func (l *Local) ListTADDecisions(owner project.ID, id TaskID, scheduleID string, window int, page PageRequest) (Page[TADDecision], error) {
	if !owner.Valid() || !id.Valid() || !ValidTADWindow(scheduleID, window) {
		return Page[TADDecision]{}, ErrInvalid
	}
	view, err := l.InspectTAD(owner, id, scheduleID)
	if err != nil {
		return Page[TADDecision]{}, err
	}
	if window > len(view.Schedule.Jobs) {
		return Page[TADDecision]{}, ErrNotFound
	}
	job := view.Schedule.Jobs[window-1]
	return listCommittedVersions(l.db, tadDecisions(owner, id, scheduleID, window), job.Decision, page,
		func(_ string, key string, raw []byte) (TADDecision, error) {
			var d TADDecision
			if json.Unmarshal(raw, &d, inboxDecodeOptions) != nil || !d.Valid() || d.ProjectID != owner ||
				d.TaskID != id || d.ScheduleID != scheduleID || d.Window != window || key != versionKey(d.Version) ||
				!d.DueAt.Equal(job.Due) || d.Revision >= job.Revision {
				return TADDecision{}, store.ErrCorrupt
			}
			return d, nil
		})
}

// TADHistoryBounds applies the task-, schedule- and window-scoped cursor.
func TADHistoryBounds(owner project.ID, id TaskID, scheduleID string, window int, page PageRequest) (uint64, int, error) {
	key, limit, err := pageBounds(tadDecisions(owner, id, scheduleID, window), page, validVersionKey)
	if err != nil || key == "" {
		return 0, limit, err
	}
	after, err := strconv.ParseUint(key, 16, 64)
	return after, limit, err
}
