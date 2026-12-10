package tracking

import (
	"context"
	json "encoding/json/v2"
	"strings"
	"time"

	"github.com/contribyard/shipit/internal/store"
)

type metricTask struct {
	created  time.Time
	build    time.Time
	since    time.Time
	phase    Phase
	status   Status
	children int
	external bool
	imported bool
	gap      bool
	done     bool
}

func (m *metricReplay) task(id TaskID) *metricTask {
	task := m.tasks[id]
	if task == nil {
		task = &metricTask{}
		m.tasks[id] = task
	}
	return task
}

func (m *metricReplay) population(task *metricTask) *FlowMetrics {
	switch {
	case task.children > 0:
		return &m.values.AggregateParents
	case task.external:
		return &m.values.ExternalPRReviews
	default:
		return &m.values.Implementation
	}
}

func (m *metricReplay) interval(task *metricTask, until time.Time) {
	if task.since.IsZero() || task.done {
		return
	}
	if until.Before(task.since) {
		task.gap = true
		return
	}
	from, to := laterTime(task.since, m.From), until
	if !from.Before(to) {
		return
	}
	flow, duration := m.population(task), to.Sub(from).Seconds()
	flow.PhaseSeconds[task.phase] += duration
	switch task.status {
	case StatusQueued:
		flow.QueueSeconds += duration
	case StatusWaitingForUser:
		flow.UserWaitSeconds += duration
	case StatusBlocked:
		flow.BlockedSeconds += duration
	}
	if task.wip() {
		flow.WIPTaskSeconds += duration
	}
}

func (t *metricTask) wip() bool {
	return !t.done && !t.since.IsZero() && t.phase != PhaseBacklog && t.phase != PhaseTAD &&
		t.status != StatusBlocked && t.status != StatusComplete
}

func (m *metricReplay) changeParent(child, next TaskID, at time.Time) {
	prior := m.parents[child]
	if prior != "" {
		m.closeLegacyBefore(prior, at)
		p := m.task(prior)
		m.interval(p, at)
		if !p.since.IsZero() {
			p.since = laterTime(at, p.since)
		}
		p.children--
	}
	if next != "" {
		m.closeLegacyBefore(next, at)
		p := m.task(next)
		m.interval(p, at)
		if !p.since.IsZero() {
			p.since = laterTime(at, p.since)
		}
		p.children++
	}
	m.parents[child] = next
}

func (m *metricReplay) workflow(e metricWorkflow) {
	m.closeLegacyBefore(e.Task, e.At)
	t := m.task(e.Task)
	if metricCreation(e.Kind) {
		t.created = e.At
		t.external = e.Kind == "workflow.external_review_created" || e.Kind == "workflow.pr_intake_created"
		t.imported = e.Kind == "task.todoist_intake"
	}
	if !e.At.Before(m.To) {
		return
	}
	if e.Kind == "task.parent_changed" || e.Parent != "" {
		m.changeParent(e.Task, e.Parent, e.At)
		if e.Kind == "task.parent_changed" {
			return
		}
	}
	if e.Position == PhaseBuild && t.build.IsZero() {
		t.build = e.At
	}
	switch {
	case e.Before != "" && (e.Before != t.phase || e.Prior != t.status || e.At.Before(t.since)):
		t.gap = true
	case e.Position != t.phase || e.Status != t.status:
		m.interval(t, e.At)
	}
	if t.phase != e.Position || t.status != e.Status {
		t.since = laterTime(e.At, t.since)
		t.phase, t.status = e.Position, e.Status
	}
	switch e.Decision {
	case Complete:
		// Work completed outside Shipit ends the measured interval
		// without a delivery.
		t.done = true
	case Repair, RetryQA, ReturnToShaping:
		m.markLegacyOrderGap(e.Task, t, e.At)
		if t.done {
			t.since = laterTime(e.At, t.since)
		}
		t.done = false
		if m.contains(e.At) {
			m.population(t).Rework[e.Decision]++
		}
	default:
		if e.Kind == "workflow.pr_revision_changed" && e.Position == PhaseQA {
			m.markLegacyOrderGap(e.Task, t, e.At)
			if t.done {
				t.done = false
				t.since = laterTime(e.At, t.since)
			}
		}
	}
}

func (m *metricReplay) deliver(d metricDelivery) {
	m.closeLegacyBefore(d.Task, d.Confirmed)
	cohort := m.deliveries
	if d.Deployment == "" {
		cohort = m.aggregates
	}
	if _, counted := cohort[d.Task]; !counted {
		cohort[d.Task] = d
	}
	t := m.task(d.Task)
	if d.Confirmed.Before(m.To) {
		m.interval(t, d.Confirmed)
		t.done = true
	}
}

func (m *metricReplay) markLegacyOrderGap(id TaskID, task *metricTask, at time.Time) {
	if d, ok := m.legacy[id]; ok && d.Confirmed.Equal(at) {
		task.gap = true
	}
}

func (m *metricReplay) closeLegacyBefore(id TaskID, at time.Time) {
	if d, ok := m.legacy[id]; ok && d.Confirmed.Before(at) {
		m.closeLegacy(d)
	}
}

func (m *metricReplay) closeLegacy(d metricDelivery) {
	delete(m.legacy, d.Task)
	m.aggregates[d.Task] = d
	if t := m.tasks[d.Task]; t != nil && !t.since.IsZero() && d.Confirmed.Before(m.To) {
		if d.Confirmed.Before(t.since) {
			t.gap = true
			return
		}
		m.interval(t, d.Confirmed)
		t.done = true
	}
}

func (m *metricReplay) finishFlow(ctx context.Context) error {
	for _, d := range m.legacy {
		if err := ctx.Err(); err != nil {
			return err
		}
		m.closeLegacy(d)
	}
	for _, t := range m.tasks {
		if err := ctx.Err(); err != nil {
			return err
		}
		m.interval(t, m.To)
		if t.wip() {
			m.population(t).WIPAtEnd++
		}
		if t.imported && t.created.Before(m.To) {
			m.values.History.ImportedTasks++
		}
		if t.gap {
			m.values.History.WorkflowGaps++
		}
	}
	for id, d := range m.deliveries {
		if err := ctx.Err(); err != nil {
			return err
		}
		t := m.task(id)
		flow := &m.values.Implementation
		if t.external {
			flow = &m.values.ExternalPRReviews
		}
		actual := m.deployments[d.Deployment].ActualAt
		effective := actual
		if actual.IsZero() {
			effective = d.Confirmed
		}
		if m.contains(effective) {
			flow.Delivered++
			if actual.IsZero() {
				flow.ConfirmationTime++
			} else {
				flow.ActualDeliveryTime++
			}
			start := t.created
			if t.imported || t.gap {
				start = time.Time{}
			}
			flow.LeadTime.record(start, actual)
			if !t.external {
				build := t.build
				if t.gap {
					build = time.Time{}
				}
				flow.BuildCycle.record(build, actual)
			}
		}
	}
	for _, d := range m.aggregates {
		if err := ctx.Err(); err != nil {
			return err
		}
		if m.contains(d.Confirmed) {
			m.values.AggregateParents.Delivered++
			m.values.AggregateParents.ConfirmationTime++
		}
	}
	for _, d := range m.deployments {
		if err := ctx.Err(); err != nil {
			return err
		}
		if m.contains(d.ActualAt) {
			m.values.Deployments.Actual++
		}
		if m.contains(d.ObservedAt) {
			m.values.Deployments.FirstObserved++
			if d.ActualAt.IsZero() {
				m.values.Deployments.ObservedWithoutActual++
			}
		}
	}
	return ctx.Err()
}

func (m *metricReplay) legacyAggregates(ctx context.Context, view store.RecordView, budget *metricReplayBudget) (map[TaskID]metricDelivery, error) {
	legacy := make(map[TaskID]metricDelivery)
	prefix := string(m.ProjectID) + "/"
	for after := prefix; ; {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		rows, _ := view.Scan(aggregateDelivery, after, metricBatchSize)
		for _, row := range rows {
			key, ok := strings.CutPrefix(row.Key, prefix)
			if !ok {
				return legacy, nil
			}
			if err := budget.consume(row.Value); err != nil {
				return nil, err
			}
			id := TaskID(key)
			if _, present := m.aggregates[id]; !present {
				var receipt aggregateReceipt
				if !id.Valid() || json.Unmarshal(row.Value, &receipt, json.RejectUnknownMembers(true)) != nil || !validTADTime(receipt.ObservedAt) {
					return nil, store.ErrCorrupt
				}
				legacy[id] = metricDelivery{Task: id, Confirmed: receipt.ObservedAt}
			}
			after = row.Key
		}
		if len(rows) < metricBatchSize {
			return legacy, nil
		}
	}
}
