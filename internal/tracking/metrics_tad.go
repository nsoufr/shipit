package tracking

import (
	"context"
	"time"

	"github.com/contribyard/shipit/internal/store"
)

type metricWindowID struct {
	schedule string
	number   int
}

type metricIncident struct {
	monitored TaskID
	first     time.Time
	recovered time.Time
}

func (m *metricReplay) monitoringPopulation(monitored TaskID) *MonitorMetrics {
	task := m.tasks[monitored]
	switch {
	case task == nil || task.created.IsZero():
		return &m.values.UnclassifiedTAD
	case task.external:
		return &m.values.ExternalPRReviews.TAD
	default:
		return &m.values.Implementation.TAD
	}
}

func (m *metricReplay) finishMonitoring(ctx context.Context, asOf time.Time) error {
	out := &m.values.Monitoring
	for _, totals := range []*MonitorMetrics{out, &m.values.Implementation.TAD, &m.values.ExternalPRReviews.TAD,
		&m.values.AggregateParents.TAD, &m.values.UnclassifiedTAD} {
		totals.Results = make(map[TADOutcome]uint64)
	}
	completed := make(map[metricWindowID]bool)
	incidents := make(map[TaskID]metricIncident)
	links := make(map[string]TaskID)
	seen := make(map[RunID]bool)
	for _, attempt := range m.attempts {
		if err := ctx.Err(); err != nil {
			return err
		}
		if seen[attempt.Run] || attempt.Finished.After(asOf) {
			continue
		}
		seen[attempt.Run] = true
		source := m.schedules[attempt.Schedule].Task
		if m.contains(attempt.Finished) {
			out.Results[attempt.Outcome]++
			m.monitoringPopulation(source).Results[attempt.Outcome]++
		}
		if attempt.Outcome == TADPassed || attempt.Outcome == TADDefect {
			completed[metricWindowID{attempt.Schedule, attempt.Window}] = true
		}
		for _, check := range attempt.Checks {
			switch check.Outcome {
			case TADDefect:
				links[check.Scope] = check.Defect
				if _, exists := incidents[check.Defect]; !exists {
					incidents[check.Defect] = metricIncident{monitored: source, first: attempt.Observed}
				}
			case TADPassed:
				if attempt.Outcome == TADPassed {
					id := links[check.Scope]
					incident, exists := incidents[id]
					if exists && incident.recovered.IsZero() && attempt.Observed.After(incident.first) {
						incident.recovered = attempt.Observed
						incidents[id] = incident
					}
				}
			}
		}
	}
	for id, schedule := range m.schedules {
		if err := ctx.Err(); err != nil {
			return err
		}
		population := m.monitoringPopulation(schedule.Task)
		for i, window := range schedule.Windows {
			if !validTADSupersession(window.Superseded, window.CanceledAt, schedule.Created) {
				return store.ErrCorrupt
			}
			if schedule.Created.After(asOf) || !m.contains(window.Due) || !window.CanceledAt.IsZero() && window.CanceledAt.Before(window.Due) {
				continue
			}
			covered := completed[metricWindowID{id, i + 1}]
			for _, totals := range []*MonitorMetrics{out, population} {
				totals.recordWindow(schedule.SetupGap, window, covered)
			}
		}
	}
	for _, incident := range incidents {
		if err := ctx.Err(); err != nil {
			return err
		}
		if m.contains(incident.first) {
			for _, totals := range []*MonitorMetrics{out, m.monitoringPopulation(incident.monitored)} {
				totals.ProductionDefects++
				totals.VerifiedRecovery.record(incident.first, incident.recovered)
			}
		}
	}
	return ctx.Err()
}

func (m *MonitorMetrics) recordWindow(setupGap bool, window metricWindow, covered bool) {
	if setupGap {
		m.SetupGapWindows++
		return
	}
	m.Due++
	if window.Superseded && window.CanceledAt.IsZero() {
		m.UnknownWindowEligibility++
	}
	if covered {
		m.Covered++
	}
}
