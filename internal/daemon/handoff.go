package daemon

import (
	"context"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/tracking"
)

const taskSplit = "task.split"

type splitParams struct {
	projectScope
	tracking.SplitInput
}

func (c Client) SplitTask(ctx context.Context, owner project.ID, input tracking.SplitInput) (tracking.SplitReceipt, error) {
	if !owner.Valid() || !input.Valid() {
		return tracking.SplitReceipt{}, tracking.ErrInvalid
	}
	scope := taskScope{projectScope{owner}, input.ChildID}
	return callTracking(ctx, c, taskSplit, splitParams{scope.projectScope, input}, func(receipt tracking.SplitReceipt) bool {
		task := receipt.Task
		return scope.matches(task) && task.Split == input.SplitOrigin && task.OriginalReport == input.Scope &&
			(receipt.ParentID == "" || receipt.ParentID.Valid() && receipt.ParentID != task.ID) &&
			task.ReachesSplitResult()
	}, true)
}

func verifiedReleaseRepository(ctx context.Context, local *tracking.Local, owner project.ID, input tracking.DecisionInput) (tracking.ProjectRepository, error) {
	if !input.Valid() {
		return tracking.ProjectRepository{}, tracking.ErrInvalid
	}
	if input.Review == (tracking.ReleaseReview{}) {
		return tracking.ProjectRepository{}, nil
	}
	repository, err := local.GetProjectRepository(owner)
	if err != nil {
		return tracking.ProjectRepository{}, err
	}
	identity := project.Identity{ID: owner, CommonDir: repository.CommonDir}
	if !identity.VerifyCommonDir() {
		return tracking.ProjectRepository{}, tracking.ErrNotFound
	}
	gitCtx, cancel := context.WithTimeout(ctx, ioTimeout)
	defer cancel()
	git := resourceGit{commonDir: repository.CommonDir}
	common, err := git.run(gitCtx, "", "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil || string(common) != repository.CommonDir+"\n" || git.verifyCommit(gitCtx, input.Review.SourceCommit) != nil {
		return tracking.ProjectRepository{}, tracking.ErrNotFound
	}
	return repository, nil
}

func matchesReleaseReview(decision tracking.HumanDecision, review tracking.ReleaseReview) bool {
	if decision.Action != tracking.Release {
		return true
	}
	if decision.Handoff == nil {
		return review == (tracking.ReleaseReview{})
	}
	return decision.Handoff.ReleaseReview == review
}
