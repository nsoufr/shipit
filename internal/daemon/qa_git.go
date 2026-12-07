package daemon

import (
	"bytes"
	"context"
	"strconv"

	"github.com/contribyard/shipit/internal/tracking"
)

func (g buildGit) fetchQASubject(ctx context.Context, subject tracking.QAPullSubject) error {
	headRef := "refs/pull/" + strconv.Itoa(subject.Pull.Number) + "/head"
	baseRef := "refs/heads/" + subject.Base.Branch
	_, err := g.command(ctx, "fetch", "--no-tags", "--no-write-fetch-head", "--no-auto-gc",
		"--", g.remote, headRef+":refs/shipit/qa/head", baseRef+":refs/shipit/qa/base")
	if err != nil {
		return err
	}
	for _, revision := range []struct{ ref, sha string }{
		{"refs/shipit/qa/head", subject.Head.SHA}, {"refs/shipit/qa/base", subject.Base.SHA},
	} {
		verified, err := g.object(ctx, "rev-parse", "--verify", revision.ref+"^{commit}")
		if err != nil || verified != revision.sha {
			return errBuildGit
		}
	}
	return nil
}

func (m *Resources) verifyQAWorkspace(ctx context.Context, run tracking.Run) error {
	_, err := m.operate(ctx, func() (OwnedResources, error) {
		bundle, err := m.local.GetRunResources(run.ProjectID, run.ID)
		if err != nil {
			return OwnedResources{}, err
		}
		return m.withWorkspace(ctx, bundle, func(ctx context.Context, w workspace) (OwnedResources, error) {
			if _, err := m.prepareWorkspace(ctx, w); err != nil {
				return w.owned, err
			}
			if _, err := w.checkCheckout(ctx, bundle.Worktree); err != nil {
				return w.owned, err
			}
			path := w.owned.Worktree
			tracked, err := w.git.run(ctx, path, "ls-files", "-v", "-z")
			if err != nil {
				return w.owned, err
			}
			for entry := range bytes.SplitSeq(tracked, []byte{0}) {
				if len(entry) > 0 && entry[0] != 'H' {
					return w.owned, ErrWorkspaceDirty
				}
			}
			state, err := w.git.run(ctx, path, "-c", "core.ignoreCase=false", "-c", "core.fileMode=true", "status", "--porcelain=v1", "-z",
				"--no-renames", "--untracked-files=no", "--ignore-submodules=none")
			if err == nil && len(state) != 0 {
				err = ErrWorkspaceDirty
			}
			return w.owned, err
		})
	})
	return err
}
