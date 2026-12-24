package tracking

import (
	"context"
	json "encoding/json/v2"
	"time"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
)

const (
	metricCheckpoint = "metrics.phase.checkpoint"
	metricBatchSize  = 512
	metricPasses     = 4
)

func metricNamespace(owner project.ID) string { return "metrics.phase.facts." + string(owner) }

// Phase facts have their own checkpoint so retained audit events can supply
// run linkage without replacing historical delivery facts.
type metricFact struct {
	Workflow *metricWorkflow `json:"workflow"`
}

type metricWorkflow struct {
	Task     TaskID    `json:"task_id"`
	Kind     string    `json:"kind"`
	At       time.Time `json:"at"`
	Position Phase     `json:"phase,omitempty"`
	Status   Status    `json:"status,omitempty"`
	Before   Phase     `json:"previous_phase,omitempty"`
	Prior    Status    `json:"previous_status,omitempty"`
	Run      RunID     `json:"run_id,omitempty"`
	Reported Status    `json:"reported_status,omitempty"`
}

func readMetricCheckpoint(view store.RecordView) (uint64, error) {
	var checkpoint uint64
	raw, err := view.Get(metricCheckpoint, "source")
	if raw != nil && err == nil && json.Unmarshal(raw, &checkpoint) != nil {
		err = store.ErrCorrupt
	}
	return checkpoint, err
}

func metricWatermarks(view store.RecordView) (evidence, head uint64, err error) {
	evidence, err = readMetricCheckpoint(view)
	head = view.EventHead(metricCheckpoint)
	if err == nil && evidence > head {
		err = store.ErrCorrupt
	}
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
			cursor, head, err := metricWatermarks(view)
			if err != nil {
				return nil, nil, err
			}
			finished = cursor == head
			if finished {
				return nil, nil, nil
			}
			var changes []store.Change
			for _, entry := range view.Events(cursor, metricBatchSize) {
				if entry.ID > head {
					break
				}
				if err := ctx.Err(); err != nil {
					return nil, nil, err
				}
				owner, fact, err := classifyMetricFact(entry)
				if err != nil {
					return nil, nil, err
				}
				if owner != "" {
					raw, _ := json.Marshal(fact)
					changes = append(changes, store.Change{Namespace: metricNamespace(owner), Key: versionKey(entry.ID), Value: raw})
				}
				cursor = entry.ID
			}
			change, event := recordWrite(metricCheckpoint, "source", cursor)
			finished = cursor == head
			return append(changes, change), []store.NewEvent{event}, nil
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

func classifyMetricFact(entry store.Event) (project.ID, metricFact, error) {
	if entry.Namespace != auditNamespace {
		return "", metricFact{}, nil
	}
	var e AuditEvent
	if json.Unmarshal(entry.Data, &e, json.RejectUnknownMembers(true)) != nil {
		return "", metricFact{}, store.ErrCorrupt
	}
	if !e.TaskID.Valid() || e.PreviousPhase == "" && !metricCreation(e.Kind) {
		return "", metricFact{}, nil
	}
	return e.ProjectID, metricFact{Workflow: &metricWorkflow{Task: e.TaskID, Kind: e.Kind, At: e.At,
		Position: e.Phase, Status: e.Status, Before: e.PreviousPhase, Prior: e.PreviousStatus, Run: e.RunID, Reported: e.ReportedStatus}}, nil
}
