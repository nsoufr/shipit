package tracking

import (
	"context"
	json "encoding/json/v2"
	"time"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
)

const maxMetricsWindow = 366 * 24 * time.Hour

type MetricsQuery struct {
	ProjectID project.ID `json:"project_id"`
	From      time.Time  `json:"from"`
	To        time.Time  `json:"to"`
}

func (q MetricsQuery) Valid() bool {
	return q.ProjectID.Valid() && validTADTime(q.From.UTC()) && validTADTime(q.To.UTC()) &&
		q.From.Before(q.To) && q.To.Sub(q.From) <= maxMetricsWindow
}

type MetricsReport struct {
	MetricsQuery
	AsOf              time.Time `json:"as_of"`
	EvidenceWatermark uint64    `json:"evidence_watermark"`
	SourceWatermark   uint64    `json:"source_watermark"`
	CaughtUp          bool      `json:"caught_up"`
	*MetricsValues
}

type MetricsValues struct {
	Implementation    FlowMetrics    `json:"implementation"`
	AggregateParents  FlowMetrics    `json:"aggregate_parents"`
	ExternalPRReviews FlowMetrics    `json:"external_pr_reviews"`
	Deployments       DeployMetrics  `json:"deployments"`
	Monitoring        MonitorMetrics `json:"tad"`
	UnclassifiedTAD   MonitorMetrics `json:"unclassified_tad"`
	History           MetricsHistory `json:"history"`
}

type MetricsHistory struct {
	ImportedTasks           uint64 `json:"imported_tasks"`
	WorkflowGaps            uint64 `json:"workflow_gaps"`
	LegacyAggregateReceipts uint64 `json:"legacy_aggregate_receipts"`
}

type DurationMetrics struct {
	Samples      uint64  `json:"samples"`
	Unknown      uint64  `json:"unknown"`
	TotalSeconds float64 `json:"total_seconds"`
}

func (d *DurationMetrics) record(from, to time.Time) {
	if from.IsZero() || to.IsZero() || to.Before(from) {
		d.Unknown++
		return
	}
	d.Samples++
	d.TotalSeconds += to.Sub(from).Seconds()
}

type FlowMetrics struct {
	Delivered          uint64                    `json:"delivered"`
	ActualDeliveryTime uint64                    `json:"actual_delivery_time"`
	ConfirmationTime   uint64                    `json:"confirmation_time"`
	LeadTime           DurationMetrics           `json:"lead_time"`
	BuildCycle         DurationMetrics           `json:"build_cycle"`
	PhaseSeconds       map[Phase]float64         `json:"phase_seconds"`
	QueueSeconds       float64                   `json:"queue_seconds"`
	UserWaitSeconds    float64                   `json:"user_wait_seconds"`
	BlockedSeconds     float64                   `json:"blocked_seconds"`
	WIPAtEnd           uint64                    `json:"wip_at_end"`
	WIPTaskSeconds     float64                   `json:"wip_task_seconds"`
	Rework             map[DecisionAction]uint64 `json:"rework"`
	TAD                MonitorMetrics            `json:"tad"`
}

type DeployMetrics struct {
	Actual                uint64 `json:"actual"`
	FirstObserved         uint64 `json:"first_observed"`
	ObservedWithoutActual uint64 `json:"observed_without_actual"`
}

type MonitorMetrics struct {
	Due                      uint64                `json:"due"`
	Covered                  uint64                `json:"covered"`
	SetupGapWindows          uint64                `json:"setup_gap_windows"`
	UnknownWindowEligibility uint64                `json:"unknown_window_eligibility"`
	Results                  map[TADOutcome]uint64 `json:"results"`
	ProductionDefects        uint64                `json:"production_defects"`
	VerifiedRecovery         DurationMetrics       `json:"verified_recovery"`
}

// QueryMetrics catches up a bounded amount of durable evidence, then reads one
// complete project snapshot or returns the two watermarks without aggregates.
func (l *Local) QueryMetrics(ctx context.Context, q MetricsQuery) (MetricsReport, error) {
	q.From, q.To = q.From.UTC(), q.To.UTC()
	if !q.Valid() || q.To.After(l.now().UTC()) {
		return MetricsReport{}, ErrInvalid
	}
	if _, err := l.GetProject(q.ProjectID); err != nil {
		return MetricsReport{}, err
	}
	if err := l.catchUpMetrics(ctx); err != nil {
		return MetricsReport{}, err
	}
	result := MetricsReport{MetricsQuery: q}
	err := l.db.ReadRecords(func(view store.RecordView) error {
		result.AsOf = l.now().UTC()
		if !validTADTime(result.AsOf) || result.AsOf.Before(q.To) {
			return ErrInvalid
		}
		var err error
		result.EvidenceWatermark, err = readMetricCheckpoint(view)
		result.SourceWatermark = view.EventHead(metricCheckpoint)
		result.CaughtUp = err == nil && result.EvidenceWatermark == result.SourceWatermark
		if !result.CaughtUp {
			return err
		}
		result.MetricsValues, err = projectMetricValues(ctx, view, q, result.AsOf)
		return err
	})
	return result, err
}

func (q MetricsQuery) contains(at time.Time) bool {
	return !at.Before(q.From) && at.Before(q.To)
}

type metricReplay struct {
	MetricsQuery
	values      MetricsValues
	tasks       map[TaskID]*metricTask
	parents     map[TaskID]TaskID
	deliveries  map[TaskID]metricDelivery
	aggregates  map[TaskID]metricDelivery
	deployments map[string]deploymentFact
	schedules   map[string]metricSchedule
	attempts    []metricAttempt
}

func projectMetricValues(ctx context.Context, view store.RecordView, q MetricsQuery, asOf time.Time) (*MetricsValues, error) {
	m := metricReplay{MetricsQuery: q, tasks: make(map[TaskID]*metricTask), parents: make(map[TaskID]TaskID),
		deliveries: make(map[TaskID]metricDelivery), aggregates: make(map[TaskID]metricDelivery),
		deployments: make(map[string]deploymentFact), schedules: make(map[string]metricSchedule)}
	for _, flow := range []*FlowMetrics{&m.values.Implementation, &m.values.AggregateParents, &m.values.ExternalPRReviews} {
		flow.PhaseSeconds = make(map[Phase]float64)
		flow.Rework = make(map[DecisionAction]uint64)
	}
	for after := ""; ; {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		rows, _ := view.Scan(metricNamespace(q.ProjectID), after, metricBatchSize)
		for _, row := range rows {
			var fact metricFact
			if err := json.Unmarshal(row.Value, &fact, json.RejectUnknownMembers(true)); err != nil {
				return nil, store.ErrCorrupt
			}
			m.apply(fact)
			after = row.Key
		}
		if len(rows) < metricBatchSize {
			break
		}
	}
	if err := m.legacyAggregates(ctx, view); err != nil {
		return nil, err
	}
	m.finishFlow()
	m.finishMonitoring(asOf)
	return &m.values, ctx.Err()
}

func (m *metricReplay) apply(f metricFact) {
	switch {
	case f.Workflow != nil:
		m.workflow(*f.Workflow)
	case f.Deployment != nil:
		m.deployments[f.Deployment.ID] = *f.Deployment
	case f.Delivery != nil:
		m.deliver(*f.Delivery)
	case f.Schedule != nil:
		m.schedules[f.Schedule.ID] = *f.Schedule
	case f.Attempt != nil:
		m.attempts = append(m.attempts, *f.Attempt)
	}
}
