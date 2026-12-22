package daemon

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/flow"
	"github.com/contribyard/shipit/internal/harness"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/tracking"
)

func TestCorrectionIsolatedAutopilotUsesCommittedReviewedSkill(t *testing.T) {
	for _, mode := range []string{"matching checkout", "changed skill", "changed companion", "main worktree"} {
		t.Run(mode, func(t *testing.T) {
			f := newResourceFixture(t)
			ctx := t.Context()
			identity, err := project.Discover(ctx, f.repo)
			resourceOK(t, err)
			_, err = f.local.EnsureProjectRepository(identity)
			resourceOK(t, err)
			skillDir := filepath.Join(f.repo, "author")
			resourceOK(t, os.Mkdir(skillDir, 0700))
			skillPath := filepath.Join(skillDir, "SKILL.md")
			companion := filepath.Join(skillDir, "reference.txt")
			const skill = "---\nname: inspect\ndescription: Test\n---\nInspect the card.\n"
			resourceOK(t, os.WriteFile(skillPath, []byte(skill), 0600))
			resourceOK(t, os.WriteFile(companion, []byte("committed companion"), 0600))
			fixtureGit(t, f.repo, "add", "author")
			fixtureGit(t, f.repo, "commit", "-m", "committed skill fixture")
			worktree := "isolated"
			switch mode {
			case "changed skill", "main worktree":
				resourceOK(t, os.WriteFile(skillPath, []byte(skill+"Uncommitted edit.\n"), 0600))
			case "changed companion":
				resourceOK(t, os.WriteFile(companion, []byte("uncommitted companion"), 0600))
			}
			if mode == "main worktree" {
				worktree = "main"
			}
			def := `{"phases":[{"name":"intake","worktree":"` + worktree + `","skills":{"inspect":"author/SKILL.md"},"autopilot":{"skill":"inspect","harness":"codex","default":"on"}}],"done":"intake"}`
			resourceOK(t, os.WriteFile(filepath.Join(f.repo, flow.RepositoryFile), []byte(def), 0600))
			candidate, err := resolveFlow(ctx, f.local, "", f.owner, "")
			resourceOK(t, err)
			view, err := resolveFlow(ctx, f.local, "", f.owner, candidate.Repository.Digest)
			resourceOK(t, err)
			task, err := f.local.CreateFlowTask(view, tracking.NewTask{Title: "Committed skill fixture"})
			resourceOK(t, err)
			claim, _, err := f.local.SelectAutopilot(view, "intake")
			resourceOK(t, err)
			run, err := f.local.BindRun(f.owner, claim.ID, claim.Revision)
			resourceOK(t, err)
			runner, err := NewRunner(f.resources)
			resourceOK(t, err)
			w := autopilotWorker{Config{nativeCodexPath: filepath.Join(f.data, "missing")}, runner}
			err = w.launch(ctx, config.Config{}, view, view.Definition.Phases[0], run, task, "", false)
			if mode == "matching checkout" || mode == "main worktree" {
				resourceError(t, err, harness.ErrCodexUnavailable)
			} else {
				resourceError(t, err, tracking.ErrConflict)
			}
			_, err = f.resources.Release(ctx, f.owner, run.ID)
			resourceOK(t, err)
		})
	}
}
