package daemon

import (
	"context"
	"errors"
	"strings"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/scm"
	"github.com/contribyard/shipit/internal/tracking"
)

func (w qaBaselineWorker) observePulls(ctx context.Context) error {
	settings, err := config.Load(w.cfg.ConfigFile)
	if err != nil {
		return nil // The scheduler reports configuration failures.
	}
	local := w.runner.resources.local
	for cursor := ""; ctx.Err() == nil; {
		page, err := local.ListProjects(tracking.PageRequest{Cursor: cursor})
		if err != nil {
			return err
		}
		for _, owner := range page.Items {
			selection, _ := settings.Project(owner.ID)
			if binding, ok := settings.BuildBinding(owner.ID); ok && local.EffectiveTrackingBackend(owner.ID, selection.Backend) != "" {
				if err := w.observeProjectPulls(ctx, owner.ID, binding, settings); err != nil {
					return err
				}
				if err := w.reconcileProjectMerges(ctx, owner.ID, binding); err != nil {
					return err
				}
			}
		}
		if cursor = page.NextCursor; cursor == "" {
			return nil
		}
	}
	return ctx.Err()
}

func (w qaBaselineWorker) observeProjectPulls(ctx context.Context, owner project.ID, binding config.BuildSCM, settings config.Config) error {
	local := w.runner.resources.local
	_, err := local.GetProjectRepository(owner)
	if errors.Is(err, tracking.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	connection, connectionErr := w.connectBuild(binding)
	for cursor := ""; ctx.Err() == nil; {
		page, err := local.ListTasks(owner, tracking.PageRequest{Cursor: cursor})
		if err != nil {
			return err
		}
		for _, task := range page.Items {
			number, ok := qaPullNumber(task.PR, binding.Repository)
			if !ok {
				continue
			}
			prior, err := local.GetPRObservation(owner, task.ID)
			if err != nil {
				return err
			}
			next := tracking.PRObservation{Pull: scm.PullRequest{Repository: binding.Repository, Number: number}, State: tracking.PRUnavailable}
			var source *tracking.PRSource
			if connectionErr == nil {
				next, source = observeTrackedPull(ctx, connection, next, task.ExternalReview)
			}
			if err := local.Reservations(settings).RecordPRObservation(ctx, task, prior, next, source); err != nil && !errors.Is(err, tracking.ErrConflict) {
				return err
			}
		}
		if cursor = page.NextCursor; cursor == "" {
			return nil
		}
	}
	return ctx.Err()
}

func observeTrackedPull(ctx context.Context, connection buildConnection, next tracking.PRObservation, external bool) (tracking.PRObservation, *tracking.PRSource) {
	pull, evidence, err := connection.publisher.ObservePullLifecycle(ctx, next.Pull, external)
	if err != nil {
		return next, nil
	}
	if strings.Contains(pull.Head.SHA, connection.token) || strings.Contains(pull.Base.SHA, connection.token) {
		return next, nil
	}
	var source *tracking.PRSource
	if *pull.State == "open" {
		subject := qaPullSubject(pull)
		if !safeObservedQASubject(subject, connection.token) {
			return next, nil
		}
		next.State = tracking.PRPending
		if external {
			source = &tracking.PRSource{Subject: subject, Context: evidence}
		}
	} else if pull.Merge != nil {
		if strings.Contains(*pull.Merge.SHA, connection.token) {
			return next, nil
		}
		next.State = tracking.PRMerged
		next.Merge.Revision = *pull.Merge.SHA
		if pull.Merge.At != nil {
			next.Merge.MergedAt = pull.Merge.At.UTC()
		}
	} else {
		next.State = tracking.PRClosed
	}
	next.PullID, next.Head, next.Base = pull.ID, pull.Head.SHA, pull.Base.SHA
	if pull.UpdatedAt != nil {
		next.ProviderUpdatedAt = pull.UpdatedAt.UTC()
	}
	return next, source
}
