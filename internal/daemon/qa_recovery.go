package daemon

import (
	"context"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/tracking"
)

func retryQARecovery(ctx context.Context, local *tracking.Local, cfg Config, p decisionParams) (*tracking.QABaseRecovery, error) {
	task, err := local.GetTask(p.ProjectID, p.TaskID)
	if err != nil || task.Phase != tracking.PhaseQA || task.Status != tracking.StatusRunning {
		return nil, err
	}
	if task.Revision != p.Revision || task.PR != p.PR || task.Plan != p.Plan {
		return nil, tracking.ErrConflict
	}
	baseline, err := local.LatestQABaseline(p.ProjectID, p.TaskID)
	if err != nil {
		return nil, err
	}
	if baseline.Outcome != tracking.QABaselineSucceeded {
		return nil, tracking.ErrTransition
	}
	settings, err := config.Load(cfg.ConfigFile)
	if err != nil {
		return nil, tracking.ErrTransition
	}
	binding, ok := settings.BuildBinding(p.ProjectID)
	if !ok || binding.Repository != baseline.Subject.Pull.Repository {
		return nil, tracking.ErrTransition
	}
	upstream, err := (builder{cfg: cfg}).connectBuild(binding)
	if err != nil {
		return nil, tracking.ErrTransition
	}
	current, err := observeQASubject(ctx, upstream.publisher, baseline.Subject.Pull)
	if err != nil || current.Pull != baseline.Subject.Pull || current.ID != baseline.Subject.ID ||
		current.Head != baseline.Subject.Head || current.Base == baseline.Subject.Base {
		return nil, tracking.ErrTransition
	}
	return &tracking.QABaseRecovery{Baseline: qaStageReference(baseline), Previous: baseline.Subject, Current: current}, nil
}
