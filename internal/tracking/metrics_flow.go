package tracking

import (
	"context"
	json "encoding/json/v2"
	"maps"
	"slices"
	"time"

	"github.com/contribyard/shipit/internal/flow"
	"github.com/contribyard/shipit/internal/store"
)

var metricStatuses = [...]Status{StatusQueued, StatusRunning, StatusWaitingForUser, StatusBlocked, StatusFailed, StatusComplete}

type metricTask struct {
	created  time.Time
	since    time.Time
	phase    Phase
	status   Status
	reached  bool
	imported bool
	gap      bool
}

type metricReplay struct {
	MetricsQuery
	values  MetricsValues
	phases  map[Phase]*PhaseMetrics
	tasks   map[TaskID]*metricTask
	reports map[RunID]Status
}

func newMetricReplay(q MetricsQuery, definition flow.Definition) metricReplay {
	m := metricReplay{MetricsQuery: q, values: MetricsValues{DonePhase: Phase(definition.Done),
		Phases: make([]PhaseMetrics, len(definition.Phases))}, phases: make(map[Phase]*PhaseMetrics),
		tasks: make(map[TaskID]*metricTask), reports: make(map[RunID]Status)}
	for i, phase := range definition.Phases {
		row := &m.values.Phases[i]
		row.Phase, row.StatusSeconds = Phase(phase.Name), make(map[Status]float64, len(metricStatuses))
		m.phases[row.Phase] = row
		for _, status := range metricStatuses {
			row.StatusSeconds[status] = 0
		}
	}
	return m
}

func projectMetricValues(ctx context.Context, view store.RecordView, q MetricsQuery, definition flow.Definition) (*MetricsValues, error) {
	budget := metricReplayBudget{rows: maxMetricReplayRows, bytes: maxMetricReplayBytes}
	m := newMetricReplay(q, definition)
	if err := m.readFacts(ctx, view, &budget); err != nil {
		return nil, err
	}
	if err := m.finish(ctx); err != nil {
		return nil, err
	}
	if err := m.readRuns(ctx, view, &budget); err != nil {
		return nil, err
	}
	return &m.values, nil
}

func (m *metricReplay) readFacts(ctx context.Context, view store.RecordView, budget *metricReplayBudget) error {
	for after := ""; ; {
		if err := ctx.Err(); err != nil {
			return err
		}
		rows, _ := view.Scan(metricNamespace(m.ProjectID), after, metricBatchSize)
		for _, row := range rows {
			if err := budget.consume(row.Value); err != nil {
				return err
			}
			var fact metricFact
			if err := json.Unmarshal(row.Value, &fact, json.RejectUnknownMembers(true)); err != nil {
				return store.ErrCorrupt
			}
			if fact.Workflow == nil {
				return store.ErrCorrupt
			}
			m.workflow(*fact.Workflow)
			after = row.Key
		}
		if len(rows) < metricBatchSize {
			return nil
		}
	}
}

func (m *metricReplay) workflow(e metricWorkflow) {
	if !e.At.Before(m.To) {
		return
	}
	if e.Kind == CardReported && e.Run.Valid() {
		m.reports[e.Run] = e.Reported
	}
	t := m.tasks[e.Task]
	if t == nil {
		t = &metricTask{}
		m.tasks[e.Task] = t
	}
	if !validReportTime(e.At) || !flow.ValidName(string(e.Position)) || !flow.ValidName(string(e.Status)) || e.At.Before(t.since) {
		t.gap = true
		t.phase, t.status = "", ""
		return
	}

	creation := metricCreation(e.Kind) && t.since.IsZero() && !t.gap
	switch {
	case creation:
		t.imported = e.Kind == "task.todoist_intake"
		if !t.imported {
			t.created = e.At
		}
	case t.phase != "" && e.Before == t.phase && e.Prior == t.status:
		m.interval(t, e.At)
		if phase := m.phases[t.phase]; phase != nil && e.Position != t.phase && m.contains(e.At) {
			phase.Throughput++
		}
	default:
		t.gap = true
	}

	if !t.reached && e.Position == m.values.DonePhase {
		t.reached = true
		if m.contains(e.At) && e.Before != e.Position {
			origin := t.created
			if t.gap {
				origin = time.Time{}
			}
			m.values.LeadTime.record(origin, e.At)
		}
	}
	t.phase, t.status, t.since = e.Position, e.Status, e.At
}

func (m *metricReplay) interval(t *metricTask, until time.Time) {
	from := laterTime(t.since, m.From)
	if phase := m.phases[t.phase]; phase != nil && from.Before(until) {
		seconds := until.Sub(from).Seconds()
		phase.Seconds += seconds
		phase.StatusSeconds[t.status] += seconds
	}
}

func (m *metricReplay) finish(ctx context.Context) error {
	for _, id := range slices.Sorted(maps.Keys(m.tasks)) {
		if err := ctx.Err(); err != nil {
			return err
		}
		t := m.tasks[id]
		m.interval(t, m.To)
		if phase := m.phases[t.phase]; phase != nil && t.status == StatusQueued {
			phase.QueuedAtEnd++
		}
		if t.gap {
			m.values.HistoryGaps++
		}
		if t.imported {
			m.values.ImportedTasks++
		}
	}
	return ctx.Err()
}
