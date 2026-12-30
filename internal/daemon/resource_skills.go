package daemon

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"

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
			if saveErr := m.recordWorktreeSkillMismatch(w, err); saveErr != nil {
				log.Printf("Shipit could not record the worktree skill mismatch for run %s: %q", w.bundle.RunID, saveErr)
			}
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
			log.Printf("Shipit could not prepare all %s worktree skills for run %s: %s", target.Target, w.bundle.RunID, targetProblem(target))
		}
	}
}

// A discovery failure is the target's own error; otherwise the skills that
// did not install carry theirs.
func targetProblem(target skills.TargetResult) string {
	if target.Error != "" {
		return target.Error
	}
	var problems []string
	for _, skill := range target.Skills {
		if skill.Status == skills.Conflict || skill.Status == skills.Failed || skill.Status == skills.Uncertain {
			problems = append(problems, fmt.Sprintf("%s %s %s", skill.Name, skill.Status, skill.Error))
		}
	}
	return strings.Join(problems, "; ")
}

// Publish the log before recording the inbox reference. Reconciliation of the
// same run keeps the original log and notice.
func (m *Resources) recordWorktreeSkillMismatch(w workspace, mismatch error) error {
	const directory = "run-logs"
	absolute := filepath.Join(m.dataDir, directory)
	if err := ownedDirectory(absolute, true, true); err != nil {
		return err
	}
	file, err := createDiagnosticLog(absolute, string(w.bundle.RunID)+"-skills-*.log")
	if err != nil {
		return err
	}
	retain := false
	defer func() {
		if !retain {
			_ = os.Remove(file.Name())
		}
	}()
	line := fmt.Sprintf("Run %s skipped worktree skill installation: %q.\n", w.bundle.RunID, mismatch)
	if err := persistDiagnosticLog(file, []byte(line)); err != nil {
		return err
	}
	reference := filepath.Join(directory, filepath.Base(file.Name()))
	retain, err = m.local.EnsureWorktreeSkillMismatch(w.bundle.ProjectID, w.bundle.RunID, reference)
	return err
}
