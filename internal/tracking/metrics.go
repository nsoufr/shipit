package tracking

import (
	"context"
	"errors"
	"time"

	"github.com/contribyard/shipit/internal/flow"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
)

const (
	maxMetricsWindow     = 366 * 24 * time.Hour
	maxMetricReplayRows  = 250_000
	maxMetricReplayBytes = 64 << 20
)

var ErrMetricsEvidenceLimit = errors.New("project metrics evidence exceeds the replay limit")

type metricReplayBudget struct {
	rows  int
	bytes int
}

func (b *metricReplayBudget) consume(raw []byte) error {
	b.rows--
	b.bytes -= len(raw)
	if b.rows < 0 || b.bytes < 0 {
		return ErrMetricsEvidenceLimit
	}
	return nil
}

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
	*HistoricalMetrics
	DonePhase     Phase           `json:"done_phase,omitempty"`
	Phases        []PhaseMetrics  `json:"phases,omitempty"`
	LeadTime      DurationMetrics `json:"lead_time,omitzero"`
	HistoryGaps   uint64          `json:"history_gaps,omitempty"`
	ImportedTasks uint64          `json:"imported_tasks,omitempty"`
}

type PhaseMetrics struct {
	Phase             Phase              `json:"phase"`
	Seconds           float64            `json:"seconds"`
	StatusSeconds     map[Status]float64 `json:"status_seconds"`
	Throughput        uint64             `json:"throughput"`
	QueuedAtEnd       uint64             `json:"queued_at_end"`
	AutopilotRuns     uint64             `json:"autopilot_runs"`
	AutopilotFailures uint64             `json:"autopilot_failures"`
}

// HistoricalMetrics is the wire shape of saved legacy daily reports.
type HistoricalMetrics struct {
	Implementation    FlowMetrics    `json:"implementation"`
	AggregateParents  FlowMetrics    `json:"aggregate_parents"`
	ExternalPRReviews FlowMetrics    `json:"external_pr_reviews"`
	Deployments       DeployMetrics  `json:"deployments"`
	Monitoring        MonitorMetrics `json:"tad"`
	UnclassifiedTAD   MonitorMetrics `json:"unclassified_tad"`
	History           MetricsHistory `json:"history"`
	// Retained for decoding historical metric snapshots.
	Throughput *ThroughputReport `json:"throughput,omitempty"`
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

// QueryMetrics uses the default definition unless the daemon supplies the
// project's configured definition. Accepted repository flows take precedence.
func (l *Local) QueryMetrics(ctx context.Context, q MetricsQuery) (MetricsReport, error) {
	return l.QueryMetricsWithFlow(ctx, q, flow.Default())
}

func (l *Local) QueryMetricsWithFlow(ctx context.Context, q MetricsQuery, configured flow.Definition) (MetricsReport, error) {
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
		result.EvidenceWatermark, result.SourceWatermark, err = metricWatermarks(view)
		if err != nil {
			return err
		}
		if result.EvidenceWatermark != result.SourceWatermark {
			return ctx.Err()
		}
		definition := configured
		accepted, _, err := read(view, flowNamespace, string(q.ProjectID), decodeFlowAcceptance)
		switch {
		case err == nil:
			definition = accepted.Manifest.Definition
		case !errors.Is(err, ErrNotFound):
			return err
		}
		result.MetricsValues, err = projectMetricValues(ctx, view, q, definition)
		result.CaughtUp = err == nil
		return err
	})
	return result, err
}

func (q MetricsQuery) contains(at time.Time) bool {
	return !at.Before(q.From) && at.Before(q.To)
}
