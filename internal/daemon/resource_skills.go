package daemon

import (
	"context"
	"log"
	"path/filepath"

	"github.com/contribyard/shipit/internal/flow"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/skills"
)

// Legacy workers already carry their guidance inline. An unavailable source
// or an installation conflict leaves that fallback available.
func (m *Resources) installWorkspaceSkills(ctx context.Context, w workspace) {
	owner := w.bundle.ProjectID
	identity := project.Identity{ID: owner, CommonDir: w.bundle.CommonDir}
	main, err := project.MainWorktree(ctx, identity)
	if err != nil {
		return
	}
	view, err := configuredFlow(m.configFile, owner)
	if err != nil {
		return
	}
	view, err = m.local.CurrentFlow(view)
	if err != nil {
		return
	}
	manifest, err := flow.ReadRepository(main.Root)
	if err != nil {
		return
	}
	p := skills.ProjectInstall{Tree: project.Worktree{Identity: identity, Root: w.owned.Worktree},
		Definition: view.Definition, Automatic: true}
	switch {
	case view.Source == "repository":
		if manifest == nil || manifest.Digest != view.AcceptedDigest || len(view.Paused) != 0 {
			return
		}
		var files []string
		for _, phase := range p.Definition.Phases {
			for _, file := range phase.Skills {
				files = append(files, file)
			}
		}
		if err := manifest.CheckSkillTrees(w.owned.Worktree, files...); err != nil {
			return
		}
		p.Source = skills.Source{Directory: w.owned.Worktree, Digests: manifest.Files}
	case manifest != nil:
		return // the candidate still requires acceptance
	case view.Source == "user":
		p.Source.Directory = filepath.Dir(m.configFile)
	}
	targets, err := skills.Install(ctx, skills.Options{Project: &p,
		BackupDir: filepath.Join(m.dataDir, "skill-backups"), ProtectedDirs: []string{main.Root, w.owned.Worktree}})
	if err != nil {
		log.Printf("Shipit could not prepare worktree skills for run %s", w.bundle.RunID)
	}
	for _, target := range targets {
		if target.Status != skills.Complete {
			log.Printf("Shipit could not prepare all %s worktree skills for run %s", target.Target, w.bundle.RunID)
		}
	}
}
