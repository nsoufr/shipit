package daemon

import (
	"context"
	json "encoding/json/v2"
	"errors"
	"log"
	"slices"
	"time"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/scm"
	"github.com/contribyard/shipit/internal/scm/publication"
	"github.com/contribyard/shipit/internal/store"
	"github.com/contribyard/shipit/internal/tracking"
)

func (w builder) buildTree(ctx context.Context, run tracking.Run, row tracking.Build, report buildReport,
	git buildGit, stopped time.Time) (string, string, error) {
	resources := w.runner.resources
	var head, tree string
	_, err := resources.operate(ctx, func() (OwnedResources, error) {
		bundle, err := resources.local.GetRunResources(run.ProjectID, run.ID)
		if err != nil || bundle.State != tracking.ResourcesReady {
			return OwnedResources{}, errors.Join(err, errBuildGit)
		}
		return resources.withWorkspace(ctx, bundle, func(ctx context.Context, workspace workspace) (OwnedResources, error) {
			if _, err := resources.prepareWorkspace(ctx, workspace); err != nil {
				return workspace.owned, err
			}
			paths, err := workspace.buildPaths(ctx)
			if err != nil || !slices.Equal(paths, report.Paths) {
				return workspace.owned, errBuildGit
			}
			git.worktree = workspace.owned.Worktree
			head, tree, err = git.materialize(ctx, row, report, stopped)
			return workspace.owned, err
		})
	})
	return head, tree, err
}

func (w builder) buildFenceFailure(ctx context.Context, run tracking.Run, result tracking.BuildResult, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if !errors.Is(err, tracking.ErrConflict) && !errors.Is(err, store.ErrConflict) {
		return err
	}
	result.Message = "Build publication authority changed before a remote write was authorized."
	return w.runner.resources.local.FinishBuild(run.ProjectID, run.ID, result)
}

func buildDraftIntent(run tracking.Run, row tracking.Build, report buildReport) scm.Publication {
	head, base := buildRevisions(row, row.Candidate.Head)
	return scm.Publication{ID: string(run.ID), Project: run.ProjectID, Kind: scm.PublishDraft,
		Pull: scm.PullRequest{Repository: row.SCM.Repository}, Head: head, Base: base,
		Title: report.Title, Body: report.Body}
}

func (w builder) finishBuildPublication(ctx context.Context, run tracking.Run, row tracking.Build, report buildReport,
	git buildGit, upstream buildConnection, result tracking.BuildResult, recovered bool) error {
	local := w.runner.resources.local
	head, headErr := git.tip(ctx, row.Branch)
	base, baseErr := git.tip(ctx, row.SCM.BaseBranch)
	result.BranchObserved = headErr == nil
	result.BranchHead = head
	gitMatches := headErr == nil && baseErr == nil && head == row.Candidate.Head && base == row.BaseSHA
	pull := row.Prior
	if pull == (tracking.BuildPull{}) {
		service := publication.New(w.db, upstream.publisher)
		intent := buildDraftIntent(run, row, report)
		switch {
		case recovered && row.DraftFenced:
			result.Publication, _ = service.Reconcile(ctx, intent)
		case !recovered && gitMatches:
			current, err := local.GetBuild(run.ProjectID, run.ID)
			if err != nil {
				return err
			}
			if current.DraftFenced {
				return w.buildFenceFailure(ctx, run, result, tracking.ErrConflict)
			}
			var fenceErr error
			published, _ := service.PublishWithDispatch(ctx, intent, func(conditions []store.Condition,
				changes []store.Change, events []store.NewEvent) error {
				fenceErr = local.CommitBuildDraftDispatch(run.ProjectID, run.ID, conditions, changes, events)
				return fenceErr
			})
			if fenceErr != nil {
				return w.buildFenceFailure(ctx, run, result, fenceErr)
			}
			if published.Status != publication.Prepared && published.Status != "" {
				result.Publication = published
			}
			if result.Publication.Status == publication.Uncertain {
				reconciled, _ := service.Reconcile(ctx, intent)
				if reconciled.Receipt.ObjectID != 0 || result.Publication.Receipt.ObjectID == 0 && reconciled.ID != "" {
					result.Publication = reconciled
				}
			}
		}
		if result.Publication.Status == publication.Confirmed || result.Publication.Status == publication.Observed {
			receipt := result.Publication.Receipt
			pull = tracking.BuildPull{Number: receipt.Pull.Number, ID: receipt.PullID, Branch: receipt.Head.Branch, Head: receipt.Head.SHA}
		}
	} else {
		pull.Head = row.Candidate.Head
	}
	if gitMatches && pull != (tracking.BuildPull{}) && verifyBuildPull(ctx, row, upstream, pull) == nil {
		result.Pull, result.Outcome = pull, tracking.BuildReady
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := local.FinishBuild(run.ProjectID, run.ID, result); err != nil {
		return err
	}
	return w.recordBuildPublication(ctx, run.ProjectID, run.ID)
}

func (w builder) recordBuildPublication(ctx context.Context, owner project.ID, id tracking.RunID) error {
	resources := w.runner.resources
	row, err := resources.local.GetBuild(owner, id)
	if err != nil || row.Candidate == (tracking.BuildCandidate{}) {
		return err
	}
	run, err := resources.local.GetRun(owner, id)
	if err != nil {
		return err
	}
	// This projection contains only strings and scalar metadata validated by the ledger.
	metadata, _ := json.Marshal(struct {
		Run            tracking.RunID          `json:"run_id"`
		Outcome        tracking.BuildOutcome   `json:"outcome"`
		Source         string                  `json:"released_source"`
		Prior          tracking.BuildPull      `json:"approved_prior_pull"`
		Candidate      tracking.BuildCandidate `json:"candidate"`
		Branch         string                  `json:"owned_branch"`
		BranchObserved bool                    `json:"remote_branch_observed"`
		BranchHead     string                  `json:"remote_branch_head"`
		DraftFenced    bool                    `json:"draft_dispatch_fenced"`
		Publication    publication.Result      `json:"draft_publication"`
		Current        tracking.BuildPull      `json:"verified_current_draft"`
	}{id, row.Outcome, row.Source, row.Prior, row.Candidate, row.Branch,
		row.BranchObserved, row.BranchHead, row.DraftFenced, row.Publication, row.CurrentPull})
	if _, err := w.runner.artifacts.WriteBuildReceipt(run, metadata); err != nil {
		return err
	}
	if row.Outcome != tracking.BuildReady {
		return nil
	}
	_, err = resources.Release(ctx, owner, id)
	if errors.Is(err, ErrWorkspaceDirty) || errors.Is(err, tracking.ErrNativeBusy) {
		return nil
	}
	return err
}

func (w builder) reconcile(ctx context.Context) error {
	local := w.runner.resources.local
	for cursor := ""; ctx.Err() == nil; {
		page, err := local.ListBuilds(tracking.PageRequest{Cursor: cursor})
		if err != nil {
			return err
		}
		for _, row := range page.Items {
			if row.Outcome == "" {
				if err := w.reconcileBuild(ctx, row); err != nil {
					return err
				}
			} else if row.Candidate != (tracking.BuildCandidate{}) {
				if err := w.recordBuildPublication(ctx, row.ProjectID, row.RunID); err != nil && ctx.Err() == nil {
					log.Printf("shipit: completed Build %s has retained resources", row.RunID)
				}
			}
		}
		if page.NextCursor == "" {
			return nil
		}
		cursor = page.NextCursor
	}
	return ctx.Err()
}

func (w builder) reconcileBuild(ctx context.Context, row tracking.Build) error {
	local := w.runner.resources.local
	run, err := local.GetRun(row.ProjectID, row.RunID)
	if err != nil {
		return err
	}
	result := tracking.BuildResult{Outcome: tracking.BuildFailed, Message: "Shipit stopped before confirming this Build's remote publication."}
	if run.State == tracking.RunPrepared {
		result.Message = "Shipit stopped before a Build process launch was authorized."
		return local.FinishBuild(run.ProjectID, run.ID, result)
	}
	execution, err := w.runner.Get(run.ProjectID, run.ID)
	if err != nil {
		return err
	}
	if execution.Completion != nil {
		result.Evidence = investigationOutputRefs(*execution.Completion)
	}
	if !execution.CapacityReleased || row.Candidate == (tracking.BuildCandidate{}) {
		if execution.CapacityReleased {
			if ref, err := w.runner.artifacts.BuildEvidenceRef(ctx, run); err == nil && !slices.Contains(result.Evidence, ref) {
				result.Evidence = append([]tracking.InboxArtifactRef{ref}, result.Evidence...)
			}
		}
		return local.FinishBuild(run.ProjectID, run.ID, result)
	}
	ref := row.Candidate.Report
	result.Evidence = append([]tracking.InboxArtifactRef{ref}, result.Evidence...)
	data, err := w.readBuildArtifact(ctx, tracking.Task{ProjectID: run.ProjectID}, run.TaskID,
		tracking.PlanVersion{ArtifactID: ref.ID, Version: ref.Version}, maxBuildReport)
	if err != nil {
		return local.FinishBuild(run.ProjectID, run.ID, result)
	}
	var report buildReport
	if err := json.Unmarshal([]byte(data), &report); err != nil {
		return err
	}
	settings, err := config.Load(w.cfg.ConfigFile)
	binding, ok := settings.BuildBinding(run.ProjectID)
	if err != nil || !ok || binding != row.SCM {
		result.Message = "The trusted Build SCM binding changed before publication could be reconciled."
		return local.FinishBuild(run.ProjectID, run.ID, result)
	}
	upstream, err := w.connectBuild(row.SCM)
	if err != nil {
		result.Message = "An authenticated GitHub user credential is required to reconcile this Build."
		return local.FinishBuild(run.ProjectID, run.ID, result)
	}
	git, err := openBuildGit(ctx, w.runner.resources.dataDir, w.cfg.BuildTransport, row.BuildSpec, upstream.token)
	if err != nil {
		return local.FinishBuild(run.ProjectID, run.ID, result)
	}
	defer git.close()
	return w.finishBuildPublication(ctx, run, row, report, git, upstream, result, true)
}
