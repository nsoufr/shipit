package daemon

import (
	"context"
	"errors"
	"os"
	"strings"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/tracking"
)

func (m *Resources) acquireMain(ctx context.Context, tree project.Worktree, run tracking.Run, commit string) (OwnedResources, error) {
	return m.operate(ctx, func() (OwnedResources, error) {
		bundle, err := m.local.BeginRunResources(run.ProjectID, run.ID, tracking.ResourceSpec{
			DataDir: m.dataDir, CommonDir: tree.CommonDir, Commit: commit, Main: tree.Root,
		})
		if err != nil {
			return OwnedResources{}, err
		}
		proof, err := verifyAutopilotMain(ctx, bundle)
		if err != nil {
			return describeResources(bundle), err
		}
		return m.advanceMain(ctx, bundle, tracking.ResourcesReady, proof)
	})
}

func verifyAutopilotMain(ctx context.Context, bundle tracking.RunResources) (*tracking.WorktreeIdentity, error) {
	tree, err := project.MainWorktree(ctx, project.Identity{ID: bundle.ProjectID, CommonDir: bundle.CommonDir})
	checkout, checkoutErr := os.Stat(bundle.Main)
	admin, adminErr := os.Stat(bundle.CommonDir)
	if err := errors.Join(err, checkoutErr, adminErr); err != nil || tree.Root != bundle.Main {
		return nil, errors.Join(ErrWorkspaceOwnership, err)
	}
	proof := &tracking.WorktreeIdentity{Checkout: worktreeInode(checkout), Admin: worktreeInode(admin), Name: "main"}
	if bundle.Worktree != nil && !matchesWorktree(bundle.Worktree, proof) {
		return nil, ErrWorkspaceOwnership
	}
	commit, err := autopilotHead(ctx, tree)
	if err != nil || commit != bundle.Commit {
		return nil, errors.Join(ErrWorkspaceDirty, err)
	}
	return proof, nil
}

func autopilotHead(ctx context.Context, tree project.Worktree) (string, error) {
	git := resourceGit{commonDir: tree.CommonDir}
	object, err := git.run(ctx, tree.Root, "rev-parse", "--verify", "--end-of-options", "HEAD^{commit}")
	commit, ended := strings.CutSuffix(string(object), "\n")
	if err != nil || !ended || !tracking.ValidResourceCommit(commit) {
		return "", errors.Join(ErrWorkspaceGit, err)
	}
	return commit, nil
}

func (m *Resources) advanceMain(ctx context.Context, bundle tracking.RunResources, state tracking.ResourceState, proof *tracking.WorktreeIdentity) (OwnedResources, error) {
	updated, err := m.advanceResources(ctx, bundle, state, proof)
	if err != nil {
		return describeResources(bundle), err
	}
	return describeResources(updated), nil
}

// Main worktrees are borrowed. Releasing the ledger never edits their files.
func (m *Resources) releaseMain(ctx context.Context, bundle tracking.RunResources) (OwnedResources, error) {
	if bundle.State != tracking.ResourcesRemoving {
		updated, err := m.advanceResources(ctx, bundle, tracking.ResourcesRemoving, bundle.Worktree)
		if err != nil {
			return describeResources(bundle), err
		}
		bundle = updated
	}
	return m.advanceMain(ctx, bundle, tracking.ResourcesReleased, bundle.Worktree)
}

// verifyContinuationWorkspace rechecks the exact worktree and its ownership
// after the batch process stops, before the continuation is published, and
// again before a person reopens the conversation there.
func (m *Resources) verifyContinuationWorkspace(ctx context.Context, bundle tracking.RunResources) error {
	if bundle.Main != "" {
		return tracking.ErrRunWorkspace
	}
	_, err := m.operate(ctx, func() (OwnedResources, error) {
		return m.withWorkspace(ctx, bundle, m.prepareWorkspace)
	})
	return err
}
