package tracking

import (
	json "encoding/json/v2"
	"errors"
	"strconv"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
)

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
		result = TADView{ProjectID: owner, TaskID: id, TaskRevision: task.Revision, PlanVersion: head.Version}
		if plan.Version != 0 {
			result.Plan = &plan
			result.Source = plan.Source
		}
		if schedule.ID != "" {
			result.Schedule = &schedule
			result.Source = schedule.Source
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
		case schedule.ID == "":
			result.BlockedReason = "No recorded monitoring schedule."
		case schedule.ID != active.ID:
			result.BlockedReason = "Monitoring schedule is superseded."
		case len(schedule.Gaps) != 0:
			result.BlockedReason = "Monitoring setup was incomplete."
		}
		return nil
	})
	return result, err
}

func tadDecisions(owner project.ID, task TaskID, schedule string, window int) string {
	return historyNamespace("tad_decisions", owner, task) + "." + schedule + "." + strconv.Itoa(window)
}

func ValidTADWindow(id string, window int) bool {
	return validID(id) && window >= 1 && window <= 8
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
