package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/daemon"
	"github.com/contribyard/shipit/internal/flow"
	"github.com/contribyard/shipit/internal/harness"
	"github.com/contribyard/shipit/internal/overview"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/sessionhost"
	"github.com/contribyard/shipit/internal/skills"
	"github.com/contribyard/shipit/internal/tracking"
	"golang.org/x/sys/unix"
)

const sessionStartHelp = "Usage: shipit [global options] session start (--prompt TEXT | --skill NAME [--phase PHASE]) [--harness claude|codex]\n"

var projectSessionTerminal = problem{"dispatch_terminal", "Open the project session from a foreground terminal with TERM and a known window size.", 4}

type projectSessionStart struct {
	request    overview.Dispatch
	client     daemon.Client
	settings   config.Config
	configFile string
}

type projectSessionReceipt struct {
	SessionID string           `json:"session_id"`
	ProjectID project.ID       `json:"project_id"`
	Harness   overview.Harness `json:"harness"`
	Status    string           `json:"status"`
}

func sessionStartCommand(ctx context.Context, global globalOptions, args []string) (any, error) {
	var prompt, skill, phase string
	var adapter string
	f := newFlags()
	f.text("prompt", &prompt)
	f.text("skill", &skill)
	f.text("phase", &phase)
	f.text("harness", &adapter)
	err := f.Parse(args)
	if errors.Is(err, flag.ErrHelp) {
		return helpText(sessionStartHelp), nil
	}
	if err != nil || f.NArg() != 0 || f.seen["prompt"] == f.seen["skill"] ||
		f.seen["prompt"] && (!overview.ValidProjectPrompt(prompt) || f.seen["phase"]) ||
		f.seen["skill"] && !flow.ValidName(skill) || f.seen["phase"] && !flow.ValidName(phase) ||
		f.seen["harness"] && adapter != string(overview.Claude) && adapter != string(overview.Codex) {
		return nil, argumentError
	}

	settings, resolved, err := global.settings()
	if err != nil {
		return nil, err
	}
	owner, err := (trackingOptions{}).project(ctx)
	if err != nil {
		known := diagnose(err)
		if known.Code == "project_discovery" {
			known.Message = "Run this command from a registered project's Git worktree."
			return nil, known
		}
		return nil, err
	}
	client := daemon.Client{RuntimeDir: resolved.RuntimeDir}
	root, err := resolveDispatchWorktree(ctx, client, owner, true)
	if err != nil {
		return nil, projectDispatchError(ctx, err)
	}
	request := overview.Dispatch{ProjectID: owner, Harness: overview.Claude, Dir: homeDir(root), Skill: skill}
	if f.seen["harness"] {
		request.Harness = overview.Harness(adapter)
	}
	var doc skills.Document
	if skill != "" {
		view, err := client.Flow(ctx, owner, "")
		if err != nil {
			return nil, projectDispatchError(ctx, err)
		}
		request.Phase, err = selectProjectSkill(view, phase, skill)
		if err != nil {
			return nil, err
		}
		if !f.seen["harness"] {
			request.Harness = overview.PhaseHarness(view, request.Phase, (overviewSession{settings: settings}).manualHarness(owner, request.Phase))
		}
		doc, err = phaseSkillDocument(view, request.Phase, skill, resolved.ConfigFile)
		if err != nil {
			return nil, problem{"dispatch_skill", "Cannot load the current phase skill. " + err.Error(), 4}
		}
		request.Inline = !doc.Current(root, skills.Target(request.Harness))
		request.SkillDigest = doc.Digest()
	}
	request.Prompt = overview.ProjectPrompt(request, doc, prompt)
	return projectSessionStart{request: request, client: client, settings: settings, configFile: resolved.ConfigFile}, nil
}

// projectDispatchError maps failures reading a project from the daemon to
// the start command's availability error. Worktree refusals carry their
// own actionable diagnostic.
func projectDispatchError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var known problem
	if errors.As(err, &known) {
		return known
	}
	return daemon.ErrUnavailable
}

func selectProjectSkill(view tracking.FlowView, phase, skill string) (tracking.Phase, error) {
	var selected tracking.Phase
	for _, definition := range view.Definition.Phases {
		if (phase == "" || phase == definition.Name) && definition.Skills[skill] != "" {
			if selected != "" {
				return "", problem{"dispatch_skill", "Several phases declare that skill. Specify --phase.", 4}
			}
			selected = tracking.Phase(definition.Name)
		}
	}
	if selected == "" {
		if view.Repository != nil && slices.ContainsFunc(view.Repository.Definition.Phases, func(definition flow.Phase) bool {
			return (phase == "" || phase == definition.Name) && definition.Skills[skill] != ""
		}) {
			return "", problem{"dispatch_skill", "Accept the current repository flow with shipit flow accept.", 4}
		}
		return "", problem{"dispatch_skill", "The skill is not declared for this project and phase. Inspect the current flow with shipit flow show.", 4}
	}
	return selected, nil
}

func (s projectSessionStart) run(ctx context.Context, stderr io.Writer) (any, error) {
	spec, err := prepareDispatch(ctx, s.client, s.settings, &codexKeys{}, s.request, s.configFile)
	if err != nil {
		return nil, err
	}
	if !harness.ValidTerminal(os.Getenv("TERM")) {
		return nil, projectSessionTerminal
	}
	// A read-write stdin already supplies the foreground terminal and
	// keeps harness output off stdout when capturing structured results.
	tty := os.Stdin
	mode, modeErr := unix.FcntlInt(tty.Fd(), unix.F_GETFL, 0)
	_, sizeErr := foregroundSize(int(tty.Fd()))
	if modeErr != nil || mode&unix.O_ACCMODE != unix.O_RDWR || sizeErr != nil {
		fd, err := unix.Open("/dev/tty", unix.O_RDWR|unix.O_CLOEXEC, 0)
		if err != nil {
			return nil, projectSessionTerminal
		}
		tty = os.NewFile(uintptr(fd), "/dev/tty")
		defer func() { _ = tty.Close() }()
		if _, err := foregroundSize(fd); err != nil {
			return nil, projectSessionTerminal
		}
	}
	h := s.request.Harness
	profile := s.settings.Launch(s.request.ProjectID, configHarness(h), string(s.request.Phase)).Summary()
	if profile == "" {
		profile = "harness default"
	}
	if _, err := fmt.Fprintf(stderr, "Harness %s · profile %s · directory %q\n", h.Name(), profile, spec.Dir); err != nil {
		return nil, outputError
	}
	host, _ := interactiveSessionHost(s.client.RuntimeDir)
	term := sessionhost.Terminal{In: tty, Out: tty, Err: tty}
	started, ending, err := startSession(ctx, host, h.Name(), spec, term)
	if err != nil {
		return nil, err
	}
	status := "exited"
	if ending == sessionhost.Detached {
		status = "detached"
	}
	return projectSessionReceipt{SessionID: started.ID, ProjectID: s.request.ProjectID, Harness: h, Status: status}, nil
}
