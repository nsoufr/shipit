package daemon

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/scm"
	"github.com/contribyard/shipit/internal/scm/github"
	"github.com/contribyard/shipit/internal/tracking"
)

const (
	prMergeMethod  = "pr.merge"
	prMergeTimeout = 45 * time.Second
)

type mergeRequest struct {
	Target    string     `json:"target"`
	ProjectID project.ID `json:"project_id,omitempty"`
	Force     bool       `json:"force,omitempty"`
}

func (c Client) MergePR(ctx context.Context, target string, owner project.ID, force bool) (tracking.MergeReceipt, error) {
	return callTracking(ctx, c, prMergeMethod, mergeRequest{Target: target, ProjectID: owner, Force: force}, tracking.MergeReceipt.Valid, true)
}

func dispatchMerge(ctx context.Context, local *tracking.Local, cfg Config, req request) (any, errorCode) {
	return track(ctx, req.Params, func(p mergeRequest) (tracking.MergeReceipt, error) {
		return mergePR(ctx, local, cfg, p)
	})
}

func mergePR(ctx context.Context, local *tracking.Local, cfg Config, p mergeRequest) (tracking.MergeReceipt, error) {
	var empty tracking.MergeReceipt
	pull, urlTarget := github.ParsePullURL(p.Target)
	taskID := tracking.TaskID(p.Target)
	if p.ProjectID != "" && !p.ProjectID.Valid() || !urlTarget && (!taskID.Valid() || p.ProjectID == "") {
		return empty, tracking.ErrInvalid
	}
	settings, err := config.Load(cfg.ConfigFile)
	if err != nil {
		return empty, ErrPRBinding
	}
	owner, binding, pull, err := resolveMerge(local, settings, p.ProjectID, pull, taskID, urlTarget)
	if err != nil {
		return empty, err
	}
	repository, err := local.GetProjectRepository(owner)
	if errors.Is(err, tracking.ErrNotFound) || err == nil &&
		!(project.Identity{ID: owner, CommonDir: repository.CommonDir}).VerifyCommonDir() {
		return empty, ErrPRBinding
	}
	if err != nil {
		return empty, err
	}
	var explicitTask tracking.TaskID
	if !urlTarget {
		explicitTask = taskID
	}
	expected, err := local.LoadMergeAuthority(owner, pull, explicitTask)
	if err != nil {
		return empty, err
	}
	connection, err := (builder{cfg: cfg}).connectBuild(binding)
	if err != nil {
		return empty, ErrPRBinding
	}
	scope := connection.publisher.Scope()
	seen, source, gates, send, err := connection.publisher.PrepareMerge(ctx, pull, expected.Task.ExternalReview)
	if err != nil {
		if expected.Prior.Scope == scope && (expected.Prior.Merged() || expected.Prior.Status == tracking.MergeUncertain) {
			return expected.Prior, nil
		}
		return empty, ErrPRProvider
	}
	if !safeMergeRead(seen, connection.token) {
		return empty, ErrPRProvider
	}
	if !expected.Observation.ProviderUpdatedAt.IsZero() && (seen.UpdatedAt == nil ||
		seen.UpdatedAt.Before(expected.Observation.ProviderUpdatedAt)) {
		return empty, tracking.ErrConflict
	}
	intent := tracking.MergeReceipt{
		ProjectID: owner, Pull: pull, PullID: seen.ID, Head: seen.Head.SHA, Scope: scope, Force: p.Force, Gates: gates,
	}
	observed, merger := mergeFact(seen)
	var subject tracking.QAPullSubject
	if send != nil {
		subject = qaPullSubject(seen)
	}
	// Re-read the current administrative binding before consuming the intent.
	latest, err := config.Load(cfg.ConfigFile)
	current, bound := latest.BuildBinding(owner)
	selection, _ := latest.Project(owner)
	if err != nil || !bound || current != binding || local.EffectiveTrackingBackend(owner, selection.Backend) == "" {
		return empty, ErrPRBinding
	}
	receipt, dispatch, err := local.BeginMerge(ctx, intent, subject, source, expected, observed, merger, send == nil)
	if err != nil || !dispatch {
		return receipt, err
	}
	revision, sendErr := send(ctx)
	kind, status, rejected := mergeRejection(sendErr)
	return local.FinishMerge(receipt, revision, kind, status, rejected)
}

func resolveMerge(local *tracking.Local, settings config.Config, selected project.ID, pull scm.PullRequest,
	taskID tracking.TaskID, urlTarget bool) (project.ID, config.BuildSCM, scm.PullRequest, error) {
	if urlTarget {
		owner, binding, err := intakeBinding(local, settings, selected, pull.Repository)
		pull.Repository = binding.Repository
		return owner, binding, pull, err
	}
	task, err := local.GetTask(selected, taskID)
	if err != nil {
		return "", config.BuildSCM{}, scm.PullRequest{}, err
	}
	selection, _ := settings.Project(selected)
	binding, bound := settings.BuildBinding(selected)
	number, linked := qaPullNumber(task.PR, binding.Repository)
	if !bound || !linked || local.EffectiveTrackingBackend(selected, selection.Backend) == "" {
		return "", config.BuildSCM{}, scm.PullRequest{}, ErrPRBinding
	}
	return selected, binding, scm.PullRequest{Repository: binding.Repository, Number: number}, nil
}

func safeMergeRead(seen scm.Observation, token string) bool {
	if strings.Contains(seen.Head.SHA, token) || strings.Contains(seen.Base.SHA, token) ||
		seen.Merge != nil && strings.Contains(*seen.Merge.SHA, token) {
		return false
	}
	return true
}

func mergeFact(seen scm.Observation) (tracking.PRMergeReceipt, int64) {
	if seen.Merge == nil {
		return tracking.PRMergeReceipt{}, 0
	}
	fact := tracking.PRMergeReceipt{Revision: *seen.Merge.SHA}
	if seen.Merge.At != nil {
		fact.MergedAt = seen.Merge.At.UTC()
	}
	var actor int64
	if seen.Merge.Actor != nil && seen.Merge.Actor.ID > 0 {
		actor = seen.Merge.Actor.ID
	}
	return fact, actor
}

func mergeRejection(err error) (scm.ErrorKind, int, bool) {
	if err == nil {
		return "", 0, false
	}
	var provider *scm.Error
	if !errors.As(err, &provider) {
		return scm.Transport, 0, false
	}
	switch provider.HTTPStatus {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusMethodNotAllowed,
		http.StatusConflict, http.StatusUnprocessableEntity, http.StatusTooManyRequests:
		return provider.Kind, provider.HTTPStatus, true
	}
	return provider.Kind, provider.HTTPStatus, provider.Kind == scm.Rejected
}

// This worker can only reconcile committed intents by GET, including intents
// targeting URLs without a task. Task-linked lifecycle projection stays in the
// trusted observer and does not depend on the result of this request.
func (w qaBaselineWorker) reconcileProjectMerges(ctx context.Context, owner project.ID, binding config.BuildSCM) error {
	local := w.runner.resources.local
	for cursor := ""; ctx.Err() == nil; {
		page, err := local.ListMerges(owner, tracking.PageRequest{Cursor: cursor})
		if err != nil {
			return err
		}
		for _, prior := range page.Items {
			// The revision may arrive before the provider supplies the actual time and actor.
			if prior.Pull.Repository != binding.Repository || !prior.Observation.MergedAt.IsZero() && prior.MergerID != 0 ||
				prior.Status != tracking.MergeUncertain && prior.Status != tracking.MergeConfirmed {
				continue
			}
			connection, err := w.connectBuild(binding)
			if err != nil || connection.publisher.Scope() != prior.Scope {
				continue
			}
			seen, _, err := connection.publisher.ObservePullLifecycle(ctx, prior.Pull, false)
			if err != nil || seen.ID != prior.PullID || seen.Merge == nil || !safeMergeRead(seen, connection.token) {
				continue
			}
			fact, merger := mergeFact(seen)
			if err := local.ReconcileMerge(prior, fact, merger); err != nil && !errors.Is(err, tracking.ErrConflict) {
				return err
			}
		}
		if cursor = page.NextCursor; cursor == "" {
			return nil
		}
	}
	return ctx.Err()
}
