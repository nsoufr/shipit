package tracking

import (
	"context"
	json "encoding/json/v2"
	"strings"
	"time"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
)

const (
	metricCheckpoint = "metrics.checkpoint"
	metricBatchSize  = 512
	metricPasses     = 4
)

func metricNamespace(owner project.ID) string { return "metrics.facts." + string(owner) }

type metricFact struct {
	Workflow   *metricWorkflow `json:"workflow,omitempty"`
	Deployment *deploymentFact `json:"deployment,omitempty"`
	Delivery   *metricDelivery `json:"delivery,omitempty"`
	Schedule   *metricSchedule `json:"schedule,omitempty"`
	Attempt    *metricAttempt  `json:"attempt,omitempty"`
	// Throughput facts, classified since Task 47.
	Publication *metricPublication `json:"publication,omitempty"`
	Merge       *metricMerge       `json:"merge,omitempty"`
}

type metricWorkflow struct {
	Task     TaskID         `json:"task_id"`
	Kind     string         `json:"kind"`
	At       time.Time      `json:"at"`
	Position Phase          `json:"phase,omitempty"`
	Status   Status         `json:"status,omitempty"`
	Before   Phase          `json:"previous_phase,omitempty"`
	Prior    Status         `json:"previous_status,omitempty"`
	Decision DecisionAction `json:"decision,omitempty"`
	Parent   TaskID         `json:"parent_id,omitempty"`
}

type metricDelivery struct {
	Task       TaskID    `json:"task_id"`
	Deployment string    `json:"deployment_id,omitempty"`
	Confirmed  time.Time `json:"confirmed_at"`
}

type metricSchedule struct {
	ID       string         `json:"id"`
	Task     TaskID         `json:"task_id"`
	Created  time.Time      `json:"created_at"`
	SetupGap bool           `json:"setup_gap,omitempty"`
	Windows  []metricWindow `json:"windows"`
}

type metricWindow struct {
	Due        time.Time `json:"due_at"`
	Superseded bool      `json:"superseded,omitempty"`
	CanceledAt time.Time `json:"superseded_at,omitzero"`
}

type metricAttempt struct {
	Run      RunID         `json:"run_id"`
	Schedule string        `json:"schedule_id"`
	Window   int           `json:"window"`
	Finished time.Time     `json:"finished_at"`
	Observed time.Time     `json:"observed_at,omitzero"`
	Outcome  TADOutcome    `json:"outcome"`
	Checks   []metricCheck `json:"checks,omitempty"`
}

type metricCheck struct {
	Scope   string     `json:"scope"`
	Outcome TADOutcome `json:"outcome"`
	Defect  TaskID     `json:"defect_id,omitempty"`
}

func readMetricCheckpoint(view store.RecordView) (uint64, error) {
	return deliveryRecord[uint64](view, metricCheckpoint, "source")
}

// readThroughputCheckpoint returns how far the throughput facts have been
// classified. A database whose checkpoint predates them has no record and
// classifies its retained history again from the first event, for those
// facts only. A new database advances both cursors together.
func readThroughputCheckpoint(view store.RecordView, checkpoint uint64) (uint64, error) {
	raw, err := view.Get(metricCheckpoint, "throughput")
	if err != nil || raw == nil {
		return 0, err
	}
	value, err := deliveryRecord[uint64](view, metricCheckpoint, "throughput")
	if err == nil && value > checkpoint {
		err = store.ErrCorrupt
	}
	return value, err
}

// metricCursors reads the main and throughput classification cursors.
func metricCursors(view store.RecordView) (checkpoint, throughput, head uint64, err error) {
	checkpoint, err = readMetricCheckpoint(view)
	head = view.EventHead(metricCheckpoint)
	if err == nil && checkpoint > head {
		err = store.ErrCorrupt
	}
	if err == nil {
		throughput, err = readThroughputCheckpoint(view, checkpoint)
	}
	return checkpoint, throughput, head, err
}

// metricWatermarks reports the lower cursor as the evidence watermark, so a
// report is complete only after both have reached the source.
func metricWatermarks(view store.RecordView) (evidence, head uint64, err error) {
	_, evidence, head, err = metricCursors(view)
	return evidence, head, err
}

func (l *Local) catchUpMetrics(ctx context.Context) error {
	var needsCatchUp bool
	err := l.db.ReadRecords(func(view store.RecordView) error {
		evidence, head, err := metricWatermarks(view)
		needsCatchUp = evidence < head
		return err
	})
	if err != nil {
		return err
	}
	if !needsCatchUp {
		return ctx.Err()
	}
	for range metricPasses {
		var finished bool
		err := l.db.WriteFromViewContext(ctx, func(view store.RecordView) ([]store.Change, []store.NewEvent, error) {
			if err := ctx.Err(); err != nil {
				return nil, nil, err
			}
			checkpoint, throughput, head, err := metricCursors(view)
			if err != nil {
				return nil, nil, err
			}
			finished = throughput == head
			if finished {
				return nil, nil, nil
			}
			// History before the main checkpoint lacks only throughput facts.
			// Those come from immutable event data, so classifying it again
			// is deterministic and leaves every earlier fact unchanged.
			rescan := throughput < checkpoint
			cursor, limit := checkpoint, head
			if rescan {
				cursor, limit = throughput, checkpoint
			}
			var changes []store.Change
			for _, entry := range view.Events(cursor, metricBatchSize) {
				if entry.ID > limit {
					break
				}
				if err := ctx.Err(); err != nil {
					return nil, nil, err
				}
				var owner project.ID
				var fact metricFact
				if rescan {
					owner, fact, err = classifyThroughputFact(entry)
				} else {
					owner, fact, err = classifyMetricFact(view, entry)
				}
				if err != nil {
					return nil, nil, err
				}
				if owner != "" {
					raw, _ := json.Marshal(fact)
					changes = append(changes, store.Change{Namespace: metricNamespace(owner), Key: versionKey(entry.ID), Value: raw})
				}
				cursor = entry.ID
			}
			var events []store.NewEvent
			if !rescan {
				change, event := deliveryWrite(metricCheckpoint, "source", cursor)
				changes, events = append(changes, change), append(events, event)
			}
			change, event := deliveryWrite(metricCheckpoint, "throughput", cursor)
			finished = cursor == head
			return append(changes, change), append(events, event), nil
		})
		if err != nil || finished {
			return err
		}
	}
	return nil
}

func metricCreation(kind string) bool {
	switch kind {
	case "task.created", "task.todoist_intake", "task.split_created", "workflow.pr_intake_created", "workflow.external_review_created":
		return true
	default:
		return false
	}
}

func classifyMetricFact(view store.RecordView, entry store.Event) (project.ID, metricFact, error) {
	decode := func(v any) error {
		if json.Unmarshal(entry.Data, v, json.RejectUnknownMembers(true)) != nil {
			return store.ErrCorrupt
		}
		return nil
	}
	switch {
	case entry.Namespace == auditNamespace:
		var e AuditEvent
		if err := decode(&e); err != nil {
			return "", metricFact{}, err
		}
		if !e.TaskID.Valid() || e.PreviousPhase == "" && e.Kind != "task.parent_changed" && !metricCreation(e.Kind) {
			return "", metricFact{}, nil
		}
		return e.ProjectID, metricFact{Workflow: &metricWorkflow{Task: e.TaskID, Kind: e.Kind, At: e.At,
			Position: e.Phase, Status: e.Status, Before: e.PreviousPhase, Prior: e.PreviousStatus,
			Decision: e.DecisionAction, Parent: e.ParentID}}, nil
	case entry.Namespace == deploymentFacts:
		var d deploymentFact
		err := decode(&d)
		return d.Owner, metricFact{Deployment: &d}, err
	case entry.Namespace == taskDelivery:
		var receipt deliveryReceipt
		if err := decode(&receipt); err != nil {
			return "", metricFact{}, err
		}
		proof, err := readDeliveryReceipt(view, receipt)
		if err != nil || proof.State != DeliveryDeployed {
			return "", metricFact{}, store.ErrCorrupt
		}
		return receipt.Subject.Owner, metricFact{Delivery: &metricDelivery{Task: receipt.Subject.Task,
			Deployment: receipt.DeploymentID, Confirmed: receipt.ObservedAt}}, nil
	case entry.Namespace == aggregateDelivery:
		var receipt scopedAggregateReceipt
		err := decode(&receipt)
		return receipt.Owner, metricFact{Delivery: &metricDelivery{Task: receipt.Task, Confirmed: receipt.ObservedAt}}, err
	case strings.HasPrefix(entry.Namespace, "tracking.tad_schedules."):
		var schedule TADSchedule
		if err := decode(&schedule); err != nil || !schedule.Valid() || entry.Namespace != tadSchedules(schedule.Subject.Owner, schedule.Subject.Task) {
			return "", metricFact{}, store.ErrCorrupt
		}
		fact := metricSchedule{ID: schedule.ID, Task: schedule.Subject.Task, Created: schedule.CreatedAt, SetupGap: len(schedule.Gaps) != 0}
		for _, job := range schedule.Jobs {
			fact.Windows = append(fact.Windows, metricWindow{Due: job.Due, Superseded: job.State == TADSuperseded, CanceledAt: job.SupersededAt})
		}
		return schedule.Subject.Owner, metricFact{Schedule: &fact}, nil
	case entry.Namespace == buildNamespace || entry.Namespace == prObservationNamespace:
		return classifyThroughputFact(entry)
	case strings.HasPrefix(entry.Namespace, "tad.attempts."):
		var attempt TADAttempt
		if err := decode(&attempt); err != nil || !attempt.valid() || entry.Namespace != tadAttempts(attempt.Repository.ProjectID) {
			return "", metricFact{}, store.ErrCorrupt
		}
		if attempt.Outcome == "" {
			return "", metricFact{}, nil
		}
		return classifyMetricAttempt(view, attempt)
	default:
		return "", metricFact{}, nil
	}
}

// classifyThroughputFact reads only the event's own immutable data: a ready
// Build run's new draft-PR receipt, or a task's terminal merge observation.
func classifyThroughputFact(entry store.Event) (project.ID, metricFact, error) {
	switch entry.Namespace {
	case buildNamespace:
		var row Build
		if json.Unmarshal(entry.Data, &row, json.RejectUnknownMembers(true)) != nil || !row.valid() {
			return "", metricFact{}, store.ErrCorrupt
		}
		if row.Outcome != BuildReady || row.Prior != (BuildPull{}) {
			return "", metricFact{}, nil
		}
		return row.ProjectID, metricFact{Publication: &metricPublication{Task: row.TaskID,
			Pull: row.CurrentPull.Revision(row.SCM.Repository).Identity, At: row.PublicationRecordedAt}}, nil
	case prObservationNamespace:
		var o PRObservation
		if json.Unmarshal(entry.Data, &o, json.RejectUnknownMembers(true)) != nil || !o.valid() {
			return "", metricFact{}, store.ErrCorrupt
		}
		if o.Merge == (PRMergeReceipt{}) {
			return "", metricFact{}, nil
		}
		return o.ProjectID, metricFact{Merge: &metricMerge{Task: o.TaskID,
			Pull:     (BuildPull{Number: o.Pull.Number}).Revision(o.Pull.Repository).Identity,
			MergedAt: o.Merge.MergedAt, ObservedAt: o.Merge.ObservedAt}}, nil
	default:
		return "", metricFact{}, nil
	}
}

func classifyMetricAttempt(view store.RecordView, attempt TADAttempt) (project.ID, metricFact, error) {
	owner := attempt.Repository.ProjectID
	run, _, err := read(view, runNamespace(owner), string(attempt.RunID), decodeRun)
	if err != nil || !run.TAD {
		return "", metricFact{}, store.ErrCorrupt
	}
	schedule, plan, err := readTADSchedule(view, owner, run.TaskID, attempt.ScheduleID)
	if err != nil || attempt.Window > len(schedule.Jobs) || !attempt.matches(schedule, attempt.Window) {
		return "", metricFact{}, store.ErrCorrupt
	}
	fact := metricAttempt{Run: attempt.RunID, Schedule: schedule.ID, Window: attempt.Window,
		Finished: attempt.FinishedAt, Observed: attempt.ObservedAt, Outcome: attempt.Outcome}
	fact.Checks, err = metricAttemptChecks(view, schedule, plan, attempt)
	if err != nil {
		return "", metricFact{}, err
	}
	return owner, metricFact{Attempt: &fact}, nil
}

// metricAttemptChecks validates persisted observations against their approved
// deployment and checks before using them in either read projection.
func metricAttemptChecks(view recordGetter, schedule TADSchedule, plan TADPlan, attempt TADAttempt) ([]metricCheck, error) {
	var checks []metricCheck
	if attempt.Outcome == TADPassed || attempt.Outcome == TADDefect || attempt.Outcome == TADPartial {
		if attempt.ObservedAt.IsZero() || len(attempt.Readings) != len(plan.Checks) {
			return nil, store.ErrCorrupt
		}
		for i, finding := range attempt.Readings {
			check := plan.Checks[i]
			if finding.Outcome != TADPassed && finding.Outcome != TADDefect {
				continue
			}
			if finding.Check != check.ID || finding.Reading == nil ||
				finding.Reading.Deployment != schedule.DeploymentID || finding.Reading.Revision != schedule.Subject.MergedRevision ||
				finding.Reading.Environment != plan.Environment || finding.Reading.Service != check.Service {
				return nil, store.ErrCorrupt
			}
			key := tadDefectKey(schedule, plan, check)
			value := check.Expected
			if finding.Outcome == TADDefect {
				link, err := deliveryRecord[tadDefectLink](view, tadDefects, key)
				if err != nil || !finding.DefectTask.Valid() || finding.DefectTask != link.Task {
					return nil, store.ErrCorrupt
				}
				value = check.Defect
			}
			if finding.Reading.Value != value {
				return nil, store.ErrCorrupt
			}
			checks = append(checks, metricCheck{Scope: key, Outcome: finding.Outcome, Defect: finding.DefectTask})
		}
	}
	return checks, nil
}
