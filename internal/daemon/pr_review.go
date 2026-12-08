package daemon

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/scm"
	"github.com/contribyard/shipit/internal/scm/github"
	"github.com/contribyard/shipit/internal/tracking"
)

const (
	prReviewMethod            = "pr.review"
	prReviewTimeout           = 35 * time.Second
	codePRBinding   errorCode = "pr_review_binding"
	codePRProvider  errorCode = "pr_review_provider"
)

var (
	ErrPRBinding  = errors.New("no usable registered GitHub binding for the pull")
	ErrPRProvider = errors.New("could not verify the exact open GitHub pull")
)

type prReviewRequest struct {
	URL       string     `json:"url"`
	ProjectID project.ID `json:"project_id,omitempty"`
}

func (c Client) ReviewPR(ctx context.Context, rawURL string, owner project.ID) (tracking.PRIntakeReceipt, error) {
	return callTracking(ctx, c, prReviewMethod, prReviewRequest{URL: rawURL, ProjectID: owner}, tracking.PRIntakeReceipt.Valid, true)
}

func dispatchPRReview(ctx context.Context, local *tracking.Local, cfg Config, req request) (any, errorCode) {
	return track(ctx, req.Params, func(p prReviewRequest) (tracking.PRIntakeReceipt, error) {
		return reviewPR(ctx, local, cfg, p)
	})
}

func reviewPR(ctx context.Context, local *tracking.Local, cfg Config, p prReviewRequest) (tracking.PRIntakeReceipt, error) {
	pull, ok := github.ParsePullURL(p.URL)
	if !ok || p.ProjectID != "" && !p.ProjectID.Valid() {
		return tracking.PRIntakeReceipt{}, tracking.ErrInvalid
	}
	settings, err := config.Load(cfg.ConfigFile)
	if err != nil {
		return tracking.PRIntakeReceipt{}, ErrPRBinding
	}
	owner, binding, err := intakeBinding(local, settings, p.ProjectID, pull.Repository)
	if err != nil {
		return tracking.PRIntakeReceipt{}, err
	}
	repository, err := local.GetProjectRepository(owner)
	if errors.Is(err, tracking.ErrNotFound) || err == nil &&
		!(project.Identity{ID: owner, CommonDir: repository.CommonDir}).VerifyCommonDir() {
		return tracking.PRIntakeReceipt{}, ErrPRBinding
	}
	if err != nil {
		return tracking.PRIntakeReceipt{}, err
	}
	connection, err := (builder{cfg: cfg}).connectBuild(binding)
	if err != nil {
		return tracking.PRIntakeReceipt{}, ErrPRBinding
	}
	pull.Repository = binding.Repository
	observed, evidence, err := connection.publisher.IntakePull(ctx, pull)
	if err != nil {
		return tracking.PRIntakeReceipt{}, ErrPRProvider
	}
	subject := qaPullSubject(observed)
	if !safeObservedQASubject(subject, connection.token) {
		return tracking.PRIntakeReceipt{}, ErrPRProvider
	}
	return local.IntakeExternalReview(ctx, owner, tracking.PRSource{Subject: subject, Context: evidence})
}

func safeObservedQASubject(subject tracking.QAPullSubject, token string) bool {
	for _, value := range []string{subject.Head.Repository.Owner, subject.Head.Repository.Name,
		subject.Base.Repository.Owner, subject.Base.Repository.Name, subject.Head.Branch, subject.Base.Branch,
		subject.Head.SHA, subject.Base.SHA} {
		if strings.Contains(value, token) {
			return false
		}
	}
	return true
}

func intakeBinding(local *tracking.Local, settings config.Config, selected project.ID, requested scm.Repository) (project.ID, config.BuildSCM, error) {
	var owner project.ID
	var binding config.BuildSCM
	for cursor := ""; ; {
		page, err := local.ListProjects(tracking.PageRequest{Cursor: cursor})
		if err != nil {
			return "", config.BuildSCM{}, err
		}
		for _, row := range page.Items {
			candidate, bound := settings.BuildBinding(row.ID)
			if selected != "" && row.ID != selected || !bound ||
				candidate.Repository.Owner != requested.Owner || candidate.Repository.Name != requested.Name {
				continue
			}
			if owner != "" {
				return "", config.BuildSCM{}, tracking.ErrConflict
			}
			owner, binding = row.ID, candidate
		}
		cursor = page.NextCursor
		if cursor == "" {
			break
		}
	}
	if owner == "" {
		return "", config.BuildSCM{}, ErrPRBinding
	}
	if projectSettings, _ := settings.Project(owner); local.EffectiveTrackingBackend(owner, projectSettings.Backend) == "" {
		return "", config.BuildSCM{}, ErrPRBinding
	}
	return owner, binding, nil
}
