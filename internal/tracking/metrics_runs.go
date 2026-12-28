package tracking

import (
	"context"
	"errors"

	"github.com/contribyard/shipit/internal/store"
)

func (m *metricReplay) readRuns(ctx context.Context, view store.RecordView, budget *metricReplayBudget) error {
	ns := runNamespace(m.ProjectID)
	for after := ""; ; {
		if err := ctx.Err(); err != nil {
			return err
		}
		rows, _ := view.Scan(ns, after, metricBatchSize)
		for _, row := range rows {
			if err := budget.consume(row.Value); err != nil {
				return err
			}
			run, err := decodeRun(ns, row.Key, row.Value)
			if err != nil {
				return err
			}
			if err := m.countRun(view, run, budget); err != nil {
				return err
			}
			after = row.Key
		}
		if len(rows) < metricBatchSize {
			return ctx.Err()
		}
	}
}

func (m *metricReplay) countRun(view store.RecordView, run Run, budget *metricReplayBudget) error {
	phase := m.phases[run.Phase]
	if phase == nil || run.Skill == "" || run.State != RunLaunchIntended || !run.LaunchIntentAt.Before(m.To) {
		return nil
	}
	execution, raw, err := read(view, harnessNamespace(run.ProjectID), string(run.ID), decodeHarnessRow)
	if err != nil {
		return errors.Join(store.ErrCorrupt, err)
	}
	if err := budget.consume(raw); err != nil {
		return err
	}
	if execution.IntendedAt != run.LaunchIntentAt || execution.TaskID != run.TaskID || execution.ClaimID != run.ClaimID {
		return store.ErrCorrupt
	}
	if m.contains(execution.IntendedAt) {
		phase.AutopilotRuns++
	}
	if execution.Completion == nil {
		return nil
	}
	if !validReportTime(execution.FinishedAt) || execution.FinishedAt.Before(execution.IntendedAt) {
		return store.ErrCorrupt
	}
	if !m.contains(execution.FinishedAt) {
		return nil
	}
	outcome := execution.Completion.Outcome
	failed := outcome != HarnessSucceeded && outcome != HarnessInteractiveReported
	if !failed && run.TaskID != "" {
		marker, raw, err := read(view, cardRunNamespace(run.ProjectID, run.TaskID), string(run.ID), decodeCardRun)
		if err != nil || !marker.Finished {
			return store.ErrCorrupt
		}
		if err := budget.consume(raw); err != nil {
			return err
		}
		failed = marker.ReportRevision <= run.TaskRevision+1 || m.reports[run.ID] == StatusFailed
	}
	if failed {
		phase.AutopilotFailures++
	}
	return nil
}
