package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/daemon"
	"github.com/contribyard/shipit/internal/harness"
	"github.com/contribyard/shipit/internal/overview"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/skills"
	"github.com/contribyard/shipit/internal/tracking"
	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

var overviewTerminal = problem{"overview_terminal", "Open overview in a foreground terminal with terminal input and output.", 4}

type overviewSession struct {
	owner        project.ID
	watchCurrent bool
	client       daemon.Client
	settings     config.Config
	targets      *dispatchTargets
}

// overviewCommand opens the overview for bare shipit. Its scope is automatic:
// the registered project for the current Git worktree, else the project picker.
func overviewCommand(ctx context.Context, opts globalOptions) (any, error) {
	if opts.json {
		return nil, argumentError
	}
	paths, runtime, err := opts.directories()
	if err != nil {
		return nil, err
	}
	// Role harnesses only choose a dispatch default; an unreadable
	// configuration leaves every phase on Claude.
	settings, _ := config.Load(paths.ConfigFile)
	resolveCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	// Without a registered worktree the overview opens the project picker. A
	// canceled context ends the session as soon as it starts.
	owner, _ := trackingOptions{}.project(resolveCtx)
	return overviewSession{owner: owner, watchCurrent: true, client: daemon.Client{RuntimeDir: runtime}, settings: settings,
		targets: &dispatchTargets{}}, nil
}

func (session overviewSession) run(ctx context.Context, stdout io.Writer) error {
	output, tty := stdout.(*os.File)
	if !tty || !term.IsTerminal(int(output.Fd())) {
		return overviewTerminal
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	model := overview.New(ctx, session.client, session.owner, session.watchCurrent)
	model.SetRoles(session.roles)
	model.SetDispatchCheck(session.dispatchCheck)
	model.SetSkillInstalled(skillInstalled)
	for {
		size, err := foregroundSize(int(os.Stdin.Fd()))
		if err != nil {
			return overviewTerminal
		}
		program := tea.NewProgram(model, tea.WithContext(ctx), tea.WithInput(os.Stdin), tea.WithOutput(output),
			tea.WithWindowSize(int(size.Col), int(size.Row)), tea.WithoutSignalHandler())
		_, err = program.Run()
		request, dispatch := model.Handoff(), model.Dispatch()
		if err != nil || ctx.Err() != nil || request.RunID == "" && dispatch.TaskID == "" {
			return errors.Join(ctx.Err(), err)
		}
		if dispatch.TaskID != "" {
			err = runDispatch(ctx, session.client, dispatch)
			// The next panel resolves the directory again.
			session.targets.clear()
		} else {
			review := tracking.NativeOpenReview{TaskRevision: request.Revision, LastAttempt: request.Last}
			_, err = runNativeTerminal(ctx, session.client, request.ProjectID, request.TaskID, request.RunID, &review)
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var known problem
		_ = errors.As(err, &known)
		model.ReturnFromNative(err, known.Message)
	}
}

// roles maps the project's configured role routes to dispatch harnesses.
func (session overviewSession) roles(owner project.ID) map[string]overview.Harness {
	settings, _ := session.settings.Project(owner)
	roles := make(map[string]overview.Harness, len(settings.Roles))
	for role, route := range settings.Roles {
		roles[role] = overview.Codex
		if route.Harness == config.ClaudeCode {
			roles[role] = overview.Claude
		}
	}
	return roles
}

// dispatchCheck tells the overview up front, without side effects, where
// the harness for a project's tasks would start and why it cannot: the
// project has no registered repository that Shipit can verify, or the
// harness is not on PATH. runDispatch re-checks both before it launches.
func (session overviewSession) dispatchCheck(owner project.ID, h overview.Harness) (string, string) {
	root, reason := session.targets.get(owner, func() (string, string) {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		return dispatchWorktree(ctx, session.client, owner)
	})
	if reason != "" {
		return "", reason
	}
	if path, err := exec.LookPath(string(h)); err != nil || !filepath.IsAbs(path) {
		return homeDir(root), h.Name() + " is not on PATH. Install it or add it to PATH, or press h to switch."
	}
	return homeDir(root), ""
}

// dispatchTargets remembers where each project's dispatches start for the
// panel, so it does not ask the daemon and Git on every redraw.
type dispatchTargets struct {
	mu      sync.Mutex
	targets map[project.ID][2]string
}

func (c *dispatchTargets) get(owner project.ID, resolve func() (string, string)) (string, string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	target, ok := c.targets[owner]
	if !ok {
		target[0], target[1] = resolve()
		if c.targets == nil {
			c.targets = make(map[project.ID][2]string)
		}
		c.targets[owner] = target
	}
	return target[0], target[1]
}

func (c *dispatchTargets) clear() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.targets = nil
}

// dispatchWorktree is the directory a dispatch for owner starts in, or why
// there is none. The Git worktree shipit was started in wins when it belongs
// to the project, since the person is working there. Otherwise it is the
// project's registered repository, read from the daemon, at its main
// worktree once Git confirms that it still belongs to that repository.
func dispatchWorktree(ctx context.Context, client daemon.Client, owner project.ID) (string, string) {
	if tree, err := project.DiscoverWorktree(ctx, ""); err == nil && tree.ID == owner {
		return tree.Root, ""
	}
	repository, err := client.GetProjectRepository(ctx, owner)
	if errors.Is(err, tracking.ErrNotFound) {
		return "", "This project has no registered repository. Run shipit init in its Git worktree."
	}
	if err != nil {
		return "", "Shipit could not read this project's registered repository. Check that the daemon is running."
	}
	tree, err := project.RegisteredWorktree(ctx, project.Identity{ID: owner, CommonDir: repository.CommonDir})
	if err == nil {
		return tree.Root, ""
	}
	location := repository.CommonDir
	if filepath.Base(location) == ".git" {
		location = filepath.Dir(location)
	}
	name := filepath.Base(location) + "'s registered repository at " + homeDir(location)
	if errors.Is(err, project.ErrPath) {
		return "", name + " is missing. Restore it there to dispatch."
	}
	return "", name + " has no working tree that Git confirms. Restore one to dispatch."
}

// homeDir abbreviates a path in the home directory for display.
func homeDir(path string) string {
	home, _ := os.UserHomeDir()
	if rest, ok := strings.CutPrefix(path, home+"/"); ok && home != "" && home != "/" {
		return "~/" + rest
	}
	return path
}

// skillInstalled reads, without side effects, whether the harness's
// personal skills hold the intact current version of a phase skill, as
// shipit skills sync and shipit init install it. SHIPIT_CLAUDE_SKILLS_DIR and
// SHIPIT_CODEX_SKILLS_DIR name the root when it was installed with an
// explicit --claude-skills-dir or --codex-skills-dir. Otherwise the skill is
// sent inline.
func skillInstalled(h overview.Harness, skill string) bool {
	return skills.PersonalSkillCurrent(skills.Target(h), skill, os.Getenv("SHIPIT_"+strings.ToUpper(string(h))+"_SKILLS_DIR"))
}

// runDispatch hands this terminal to a fresh interactive harness session in
// a worktree of the task's project, as if the person had started it there,
// and takes the terminal back when it exits. It resolves the directory
// again and refuses one that is no longer the reviewed directory. It records
// nothing and starts no daemon execution.
func runDispatch(ctx context.Context, client daemon.Client, request overview.Dispatch) error {
	name := request.Harness.Name()
	root, reason := dispatchWorktree(ctx, client, request.ProjectID)
	if reason != "" {
		return problem{"dispatch_worktree", reason, 4}
	}
	if homeDir(root) != request.Dir {
		return problem{"dispatch_worktree", "The project's directory changed since the review. Review the dispatch again.", 4}
	}
	cmd, err := harness.DispatchCommand(string(request.Harness), root, request.Prompt)
	if err != nil {
		return problem{"dispatch_cli", name + " is not on PATH. Install it or add it to PATH, then try again.", 1}
	}
	// The harness gets its own foreground process group, so Ctrl-C and
	// Ctrl-Z reach it and not the overview.
	fd := int(os.Stdin.Fd())
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Foreground: true, Ctty: fd}
	signal.Ignore(syscall.SIGTTOU)
	defer signal.Reset(syscall.SIGTTOU)
	err = cmd.Run()
	// A background process group takes the terminal back without SIGTTOU.
	_ = unix.IoctlSetPointerInt(fd, unix.TIOCSPGRP, unix.Getpgrp())
	var exit *exec.ExitError
	switch {
	case errors.As(err, &exit) && exit.ExitCode() < 0:
		return problem{"dispatch_signal", name + " was stopped by a signal.", 1}
	case errors.As(err, &exit):
		return problem{"dispatch_exit", fmt.Sprintf("%s exited with status %d.", name, exit.ExitCode()), 1}
	case err != nil:
		return problem{"dispatch_start", name + " could not start. Check the executable on PATH.", 1}
	}
	return nil
}
