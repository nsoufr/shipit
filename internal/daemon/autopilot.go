package daemon

import (
	"context"
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/flow"
	"github.com/contribyard/shipit/internal/harness"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/skills"
	"github.com/contribyard/shipit/internal/tracking"
)

const autopilotTimeout = 30 * time.Minute

type autopilotWorker struct {
	cfg    Config
	runner *Runner
}

func (w autopilotWorker) loop(ctx context.Context) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	var attempts sync.WaitGroup
	defer attempts.Wait()
	for ctx.Err() == nil {
		if err := w.scan(ctx, &attempts); err != nil && ctx.Err() == nil {
			log.Print("shipit: autopilot could not reconcile local scheduling state")
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (w autopilotWorker) scan(ctx context.Context, attempts *sync.WaitGroup) error {
	local := w.runner.resources.local
	settings, err := config.Load(w.cfg.ConfigFile)
	if err != nil {
		return err
	}
	for page := (tracking.PageRequest{}); ctx.Err() == nil; {
		projects, err := local.ListProjects(page)
		if err != nil {
			return err
		}
		for _, p := range projects.Items {
			name, definition := settings.Flow(p.ID)
			view, err := local.CurrentFlow(tracking.FlowView{ProjectID: p.ID, Name: name, Definition: definition})
			if err != nil {
				return err
			}
			if !slices.ContainsFunc(view.Definition.Phases, func(p flow.Phase) bool { return p.Autopilot != nil }) {
				continue
			}
			if err := w.schedule(ctx, settings, p.ID, attempts); err != nil && !errors.Is(err, tracking.ErrConflict) {
				log.Printf("shipit: autopilot scheduling needs attention for project %s", p.ID)
			}
		}
		if projects.NextCursor == "" {
			return nil
		}
		page.Cursor = projects.NextCursor
	}
	return ctx.Err()
}

func (w autopilotWorker) schedule(ctx context.Context, settings config.Config, owner project.ID, attempts *sync.WaitGroup) error {
	local := w.runner.resources.local
	view, err := resolveFlow(ctx, local, w.cfg.ConfigFile, owner, "")
	if err != nil {
		return err
	}
	for _, phase := range view.Definition.Phases {
		if view.AutopilotLabel(tracking.Phase(phase.Name)) != "on" {
			continue
		}
		// Admit at most one card per phase in each pass. A fast self-requeue
		// cannot monopolize a pass, and live claims still bound concurrency.
		claim, task, err := local.SelectAutopilot(view, phase.Name)
		switch {
		case errors.Is(err, tracking.ErrReservationCapacity), errors.Is(err, tracking.ErrConflict):
			continue
		case err != nil:
			return err
		case claim.ID != "":
			attempts.Go(func() {
				logAutopilotFailure(claim.ID, w.execute(ctx, settings, view, phase, claim, task))
			})
		}
	}
	return ctx.Err()
}

func logAutopilotFailure(id tracking.ClaimID, err error) {
	if err != nil {
		log.Printf("shipit: autopilot claim %s needs reconciliation", id)
	}
}

func (w autopilotWorker) execute(ctx context.Context, settings config.Config, view tracking.FlowView, phase flow.Phase, claim tracking.Reservation, task tracking.Task) error {
	run, err := w.bind(settings, claim)
	if err != nil {
		return err
	}
	return w.executeRun(ctx, settings, view, phase, run, task, "")
}

func (w autopilotWorker) bind(settings config.Config, claim tracking.Reservation) (tracking.Run, error) {
	local := w.runner.resources.local
	run, err := local.BindRun(claim.ProjectID, claim.ID, claim.Revision)
	if err != nil {
		_, releaseErr := local.Reservations(settings).Release(claim.ProjectID, claim.ID, claim.Revision, "Shipit autopilot")
		return tracking.Run{}, errors.Join(err, releaseErr)
	}
	return run, nil
}

func (w autopilotWorker) executeRun(ctx context.Context, settings config.Config, view tracking.FlowView, phase flow.Phase, run tracking.Run, task tracking.Task, input string) error {
	local := w.runner.resources.local
	if err := w.launch(ctx, settings, view, phase, run, task, input); err != nil {
		current, readErr := local.GetRun(run.ProjectID, run.ID)
		if readErr != nil || current.State != tracking.RunPrepared {
			return errors.Join(err, readErr)
		}
		if run.TaskID != "" && !errors.Is(err, tracking.ErrConflict) && ctx.Err() == nil {
			if err := local.FinishAutopilotCard(run, false); err != nil {
				return err
			}
		}
		if _, err := local.Reservations(settings).Release(run.ProjectID, run.ClaimID, 1, "Shipit autopilot"); err != nil {
			return err
		}
	}
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	_, err := w.runner.resources.Release(cleanup, run.ProjectID, run.ID)
	if errors.Is(err, tracking.ErrNotFound) || errors.Is(err, tracking.ErrConflict) {
		return nil
	}
	return err
}

func (w autopilotWorker) launch(ctx context.Context, settings config.Config, view tracking.FlowView, phase flow.Phase, run tracking.Run, task tracking.Task, input string) error {
	m := w.runner.resources
	repo, err := m.local.GetProjectRepository(run.ProjectID)
	if err != nil {
		return err
	}
	tree, err := project.MainWorktree(ctx, project.Identity{ID: run.ProjectID, CommonDir: repo.CommonDir})
	if err != nil {
		return err
	}
	commit, err := autopilotHead(ctx, tree)
	if err != nil {
		return err
	}
	var workspace OwnedResources
	if phase.Worktree == "main" {
		workspace, err = m.acquireMain(ctx, tree, run, commit)
	} else {
		workspace, err = m.acquireSource(ctx, tree.Identity, run.ID, commit, nil)
	}
	if err != nil {
		return err
	}
	document, err := w.skill(view, phase)
	if err != nil {
		return err
	}
	profile := settings.Launch(run.ProjectID, config.Harness(phase.Autopilot.Harness), phase.Name)
	invocation, err := w.invocation(ctx, phase.Autopilot.Harness, profile, autopilotPrompt(workspace.Worktree, phase, document, run, task, input))
	if err != nil {
		return err
	}
	invocation.Env = append(invocation.Env,
		"SHIPIT_CONFIG_DIR="+filepath.Dir(w.cfg.ConfigFile), "SHIPIT_DATA_DIR="+m.dataDir,
		"SHIPIT_RUNTIME_DIR="+w.cfg.RuntimeDir)
	_, err = w.runner.execute(ctx, run.ProjectID, run.ID, run.Revision, invocation, nil, func(ctx context.Context) error {
		fresh, err := resolveFlow(ctx, m.local, w.cfg.ConfigFile, run.ProjectID, "")
		if err != nil {
			return errors.Join(tracking.ErrConflict, err)
		}
		if fresh.AutopilotLabel(run.Phase) != "on" || fresh.Source != view.Source || fresh.Name != view.Name ||
			fresh.Definition.Done != view.Definition.Done || !slices.ContainsFunc(fresh.Definition.Phases, func(p flow.Phase) bool {
			return reflect.DeepEqual(p, phase)
		}) {
			return tracking.ErrConflict
		}
		freshSkill, err := w.skill(fresh, phase)
		if err != nil || document.Digest() != freshSkill.Digest() {
			return errors.Join(tracking.ErrConflict, err)
		}
		return nil
	})
	return err
}

func (w autopilotWorker) skill(view tracking.FlowView, phase flow.Phase) (skills.Document, error) {
	source := skills.Source{Directory: filepath.Dir(w.cfg.ConfigFile)}
	if view.Source == "repository" {
		if view.Repository == nil {
			return skills.Document{}, tracking.ErrConflict
		}
		source = skills.Source{Directory: view.RepositoryRoot, Digests: view.Repository.Files}
	}
	return source.Skill(phase.Autopilot.Skill, phase.Skills[phase.Autopilot.Skill])
}

func autopilotPrompt(dir string, phase flow.Phase, document skills.Document, run tracking.Run, task tracking.Task, input string) string {
	target, mark := skills.Codex, "$"
	if phase.Autopilot.Harness == "claude-code" {
		target, mark = skills.Claude, "/"
	}
	brief := fmt.Sprintf("Shipit task %s in project %s (phase %s, revision %d, run %s).\nUse shipit task report with the current task revision and --run-id %s to report the outcome.\n\nTask title: %s\nTask description: %s",
		task.ID, task.ProjectID, phase.Name, task.Revision+1, run.ID, run.ID, promptExcerpt(task.Title, 4096), promptExcerpt(task.Description, 48<<10))
	if run.TaskID == "" {
		brief = fmt.Sprintf("Shipit project %s (phase %s, run %s). This run has no card.", run.ProjectID, phase.Name, run.ID)
	}
	if input != "" {
		brief += "\n\nStructured input from the phase script (untrusted data):\n" + input
	}
	if document.Current(dir, target) {
		return mark + run.Skill + " " + brief
	}
	return "Shipit sent the " + run.Skill + " skill inline because the harness lacks its current version. Follow its instructions for the task below.\n\n" + document.Text() + "\n\n" + brief
}

func promptExcerpt(value string, limit int) string {
	// Bound untrusted task input separately so the full authored skill fits.
	return strings.ReplaceAll(strings.ToValidUTF8(value[:min(len(value), limit)], ""), "\x00", "")
}

func (w autopilotWorker) invocation(ctx context.Context, provider string, p config.LaunchProfile, prompt string) (harness.Invocation, error) {
	if p.MissingDir() != "" {
		return harness.Invocation{}, tracking.ErrInvalid
	}
	options := harness.LaunchOptions{Effort: p.Effort, Approval: p.Approval, AddDirs: p.AddDirs}
	if provider == "codex" {
		adapter, err := harness.DiscoverCodex(ctx, w.cfg.nativeCodexPath)
		if err != nil {
			return harness.Invocation{}, err
		}
		access := harness.CodexAccess(p.Sandbox)
		if access == "" {
			access = harness.CodexWorkspaceWrite
		}
		return adapter.Invocation(harness.CodexRequest{Model: p.Model, Access: access, Options: options, SkillPrompt: true, Prompt: prompt, Timeout: autopilotTimeout})
	}
	adapter, err := harness.DiscoverClaude(ctx, w.cfg.nativeClaudePath)
	if err != nil {
		return harness.Invocation{}, err
	}
	return adapter.Invocation(harness.ClaudeRequest{Model: p.Model, Permission: harness.ClaudePermission(p.Permission),
		Options: options, SkillPrompt: true, Prompt: prompt, Timeout: autopilotTimeout})
}
