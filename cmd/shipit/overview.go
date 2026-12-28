package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/conversations"
	"github.com/contribyard/shipit/internal/daemon"
	"github.com/contribyard/shipit/internal/harness"
	"github.com/contribyard/shipit/internal/overview"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/sessionhost"
	"github.com/contribyard/shipit/internal/skills"
	"github.com/contribyard/shipit/internal/tracking"
	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

var overviewTerminal = problem{"overview_terminal", "Open overview in a foreground terminal with terminal input and output.", 4}

// foregroundSize is the window size of the terminal fd, while this process
// is its foreground job.
func foregroundSize(fd int) (*unix.Winsize, error) {
	group, err := unix.IoctlGetInt(fd, unix.TIOCGPGRP)
	if err != nil || group != unix.Getpgrp() {
		return nil, overviewTerminal
	}
	size, err := unix.IoctlGetWinsize(fd, unix.TIOCGWINSZ)
	if err != nil || size.Row == 0 || size.Col == 0 {
		return nil, overviewTerminal
	}
	return size, nil
}

type overviewSession struct {
	owner        project.ID
	watchCurrent bool
	client       daemon.Client
	settings     config.Config
	configFile   string
	dataDir      string
	targets      *dispatchTargets
	codex        *codexKeys
	runtime      string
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
	return overviewSession{owner: owner, watchCurrent: true, client: daemon.Client{RuntimeDir: runtime}, settings: settings, configFile: paths.ConfigFile, dataDir: paths.DataDir,
		targets: &dispatchTargets{}, codex: &codexKeys{}, runtime: runtime}, nil
}

func (session overviewSession) run(ctx context.Context, stdout io.Writer) error {
	output, tty := stdout.(*os.File)
	if !tty || !term.IsTerminal(int(output.Fd())) {
		return overviewTerminal
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	model := overview.New(ctx, session.client, session.owner, session.watchCurrent)
	model.SetDispatchCheck(session.dispatchCheck)
	model.SetManualHarness(session.manualHarness)
	model.SetLaunchNote(session.codex.note)
	model.SetLaunchProfile(session.launchProfile)
	model.SetProjectSkill(session.projectSkill)
	claude, codex := harnessStores(os.Getenv)
	model.SetConversations(session.conversationFinder(claude, codex))
	model.SetUsage(usageReader{client: session.client, sources: []conversations.UsageSource{claude, codex}}.overview,
		session.settings.QuotaWarningPercent())
	model.SetPalette(overview.DetectPalette(os.Getenv))
	host := session.sessionHost(model)
	if remote, ok := host.(daemonHost); ok {
		model.SetBatchLauncher(session.batchLauncher(remote))
	}
	daemonChecked := false
	for {
		size, err := foregroundSize(int(os.Stdin.Fd()))
		if err != nil {
			return overviewTerminal
		}
		// A daemon is started only once every check the overview needs to
		// open in the foreground has passed: these are the checks of
		// interactiveTerminal, which shipit init uses.
		if !daemonChecked {
			cfg := daemon.Config{DataDir: session.dataDir, RuntimeDir: session.runtime, ConfigFile: session.configFile}
			if err := ensureDaemon(ctx, session.client, cfg); err != nil {
				return err
			}
			daemonChecked = true
		}
		program := tea.NewProgram(model, tea.WithContext(ctx), tea.WithInput(os.Stdin), tea.WithOutput(output),
			tea.WithWindowSize(int(size.Col), int(size.Row)), tea.WithoutSignalHandler())
		_, err = program.Run()
		dispatch, attach, reopen := model.Dispatch(), model.Reattach(), model.Reopen()
		if err != nil || ctx.Err() != nil || dispatch.TaskID == "" && attach.ID == "" && reopen.TaskID == "" {
			return errors.Join(ctx.Err(), err)
		}
		ending := sessionhost.Exited
		switch {
		case dispatch.TaskID != "":
			attach, ending, err = runDispatch(ctx, session.client, session.settings, host, session.codex, dispatch, session.configFile)
			// The next view resolves the directory and checks Codex again.
			session.targets.clear()
			session.codex.clear()
		case reopen.Run != "":
			attach, ending, err = openRun(ctx, host, reopen)
		case reopen.TaskID != "":
			attach, ending, err = runReopen(ctx, session.client, session.settings, host, session.codex, reopen, session.configFile)
			session.codex.clear()
		default:
			ending, err = host.Attach(ctx, attach.ID, terminal)
			if err != nil {
				err = sessionAttach
			}
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if ending == sessionhost.Detached {
			model.ReturnDetached(attach)
			continue
		}
		var known problem
		_ = errors.As(err, &known)
		model.ReturnFromSession(err, known.Message)
	}
}

// terminal is the person's terminal, which sessions are shown in.
var terminal = sessionhost.Terminal{In: os.Stdin, Out: os.Stdout, Err: os.Stderr}

// backgroundUnavailable is the overview's note without tmux.
const backgroundUnavailable = "Background sessions need tmux; dispatch runs in the foreground."

// sessionHost keeps dispatched sessions running in the background on
// Shipit's own tmux server in the runtime directory when tmux is usable:
// the daemon starts and ends them, and the overview lists them and shows
// them in this terminal. Otherwise it runs them in the foreground, in this
// process.
func (session overviewSession) sessionHost(model *overview.Model) sessionhost.Host {
	self, _ := os.Executable()
	tmux := sessionhost.NewTmux(session.runtime, []string{self, sessionLauncher})
	if tmux.Available() != nil {
		model.SetSessions(nil, backgroundUnavailable)
		return sessionhost.NewForeground()
	}
	host := daemonHost{tmux, session.client}
	model.SetSessions(host, "")
	return host
}

// daemonHost is the background host of the overview. The daemon owns the
// sessions: it starts them, records them and ends them. The overview reads
// the running ones from tmux, which stays the truth about what is live, and
// attaches to them directly.
type daemonHost struct {
	*sessionhost.Tmux
	client daemon.Client
}

// Start refuses: the overview never creates a background session itself.
func (daemonHost) Start(context.Context, sessionhost.Spec) (sessionhost.Session, error) {
	return sessionhost.Session{}, sessionhost.ErrUnavailable
}

// Kill asks the daemon to end the session.
func (h daemonHost) Kill(ctx context.Context, id string) error {
	_, err := h.client.EndDispatchSession(ctx, id)
	if errors.Is(err, tracking.ErrNotFound) {
		return sessionhost.ErrNotFound
	}
	return err
}

// start asks the daemon for the session of a dispatch or a resume and shows
// it in this terminal until the person detaches from it or it ends. When
// the daemon refuses or does not answer, nothing is started here.
func (h daemonHost) start(ctx context.Context, name string, request daemon.DispatchRequest) (sessionhost.Session, sessionhost.Ending, error) {
	record, err := h.client.StartDispatchSession(ctx, request)
	if err != nil {
		return sessionhost.Session{}, sessionhost.Exited, dispatchRefusal(err, name, request.Kind == tracking.DispatchKindResume)
	}
	return h.show(ctx, record)
}

// show attaches this terminal to a session the daemon started.
func (h daemonHost) show(ctx context.Context, record tracking.DispatchSession) (sessionhost.Session, sessionhost.Ending, error) {
	kind := "resume"
	if record.Kind == tracking.DispatchKindDispatch {
		if kind = record.Skill; kind == "" {
			kind = "custom"
		}
	}
	started := sessionhost.Session{ID: record.Session, Dir: record.Dir, Started: record.StartedAt,
		Labels: sessionhost.Labels{Project: string(record.ProjectID), Task: string(record.TaskID), Harness: record.Harness, Kind: kind,
			Phase: string(record.Phase), Conversation: record.Conversation, DispatchToken: record.DispatchToken}}
	ending, err := h.Attach(ctx, started.ID, terminal)
	if err != nil {
		err = sessionAttach
	}
	return started, ending, err
}

var sessionAttach = problem{"session_attach", "Shipit could not show the session. Check that tmux is on PATH.", 1}

// dispatchDaemon reports a daemon that does not answer a dispatch or a
// resume. The overview starts no session in its place.
func dispatchDaemon(name string) problem {
	return problem{"dispatch_daemon", "The Shipit daemon is not answering, so " + name + " was not started. Quit and run shipit to start the daemon.", 3}
}

// dispatchRefusal says why the daemon started no session for a harness.
func dispatchRefusal(err error, name string, resume bool) problem {
	switch {
	case errors.Is(err, daemon.ErrDispatchDirectory) && resume:
		return reopenWorktree
	case errors.Is(err, daemon.ErrDispatchDirectory):
		return problem{"dispatch_worktree", "The project's directory is no longer a worktree of this project. Review the dispatch again.", 4}
	case errors.Is(err, tracking.ErrRunBusy):
		return problem{"dispatch_open", "This conversation is already open in a session that reopened its autopilot run. Return to that session with r.", 6}
	case errors.Is(err, daemon.ErrDispatchHarness):
		return problem{"dispatch_cli", name + " is not on PATH for the Shipit daemon. Add it to PATH in the shell that starts the daemon, " +
			"run shipit daemon kill and then shipit, and try again.", 1}
	case errors.Is(err, daemon.ErrDispatchLaunch):
		return problem{"launch_directory", "An extra directory configured for " + name + " is missing or not a directory. " +
			"Restore it, or change it with shipit project launch set or unset.", 4}
	case errors.Is(err, daemon.ErrDispatchCardTools):
		return launchCardTools(name)
	case errors.Is(err, daemon.ErrDispatchCardServer):
		return launchCardServer(name)
	case errors.Is(err, tracking.ErrConflict):
		return reopenPhase
	case errors.Is(err, tracking.ErrNotFound):
		return problem{"dispatch_task", "The task no longer exists, so " + name + " was not started.", 4}
	case errors.Is(err, daemon.ErrUncertainWrite):
		return problem{"dispatch_daemon", "The Shipit daemon stopped answering while it was starting " + name +
			". If its session is listed, return to it with r.", 3}
	case errors.Is(err, daemon.ErrUnavailable):
		return dispatchDaemon(name)
	case errors.Is(err, daemon.ErrDispatchTmux):
		return problem{"dispatch_tmux", "tmux 3 or later is missing or unusable for the Shipit daemon. Add it to PATH in the shell that starts the daemon, " +
			"run shipit daemon kill and then shipit, and try again.", 1}
	case errors.Is(err, daemon.ErrDispatchHost):
		return problem{"dispatch_start", "Shipit could not start a session for " + name + ". Check tmux and try again.", 1}
	case errors.Is(err, daemon.ErrDispatchPrompt):
		return problem{"dispatch_prompt", "The prompt for " + name + " is longer than 96 KiB, the most a session can start with. " +
			"Shorten the task's title or the prompt and try again.", 4}
	case errors.Is(err, daemon.ErrDispatchBusy):
		return problem{"dispatch_busy", "The Shipit daemon is busy starting or ending other sessions, so " + name + " was not started. Try again in a moment.", 3}
	case errors.Is(err, tracking.ErrInvalid):
		return problem{"dispatch_request", "The Shipit daemon refused the request to start " + name + " as invalid. Review it again. " +
			"If it happens again, the overview and the daemon may be different versions: quit, run shipit daemon kill and then shipit.", 4}
	}
	return problem{"dispatch_failed", "The Shipit daemon could not start a session for " + name + " and reported an error of its own. Try again.", 1}
}

// openRun asks the daemon to resume the conversation of an ended autopilot
// run in a background session, and shows it. The daemon finds the
// conversation and the run's checkout itself and holds the checkout while
// the session is open. There is no session in the foreground for a run.
func openRun(ctx context.Context, host sessionhost.Host, request overview.Reopen) (sessionhost.Session, sessionhost.Ending, error) {
	remote, owned := host.(daemonHost)
	if !owned {
		return sessionhost.Session{}, sessionhost.Exited, problem{"run_tmux", "Reopening an autopilot run needs tmux 3 or later on PATH.", 1}
	}
	record, err := remote.client.OpenRunSession(ctx, daemon.RunSessionRequest{ProjectID: request.ProjectID, TaskID: request.TaskID,
		RunID: request.Run, Revision: request.Revision})
	if err != nil {
		return sessionhost.Session{}, sessionhost.Exited, runRefusal(err, overview.Harness(request.Conversation.Harness).Name())
	}
	return remote.show(ctx, record)
}

// runRefusal says why the daemon did not reopen an autopilot run.
func runRefusal(err error, name string) problem {
	switch {
	case errors.Is(err, tracking.ErrRunBusy):
		return problem{"run_busy", "The card has a running agent, or this conversation is already open in another session. " +
			"Return to it with r, or end it with x, and try again.", 6}
	case errors.Is(err, tracking.ErrRunMissing):
		return problem{"run_missing", "The daemon has no verified conversation of this run, so there is nothing to resume.", 5}
	case errors.Is(err, tracking.ErrRunWorkspace):
		return problem{"run_workspace", "The run's checkout is released, changed place or is no longer the one Shipit made. " +
			"Inspect it and its Git worktree registration.", 6}
	case errors.Is(err, daemon.ErrRunProcess):
		return problem{"run_process", "A " + name + " process still runs in the run's checkout. End it, then open the run again.", 6}
	case errors.Is(err, harness.ErrNativeIncompatible):
		return problem{"run_cli", "Resuming the run needs " + harness.NativeReleases + ". The CLI the daemon found is not one of these " +
			"releases, lacks the resume options Shipit uses, or failed to answer --version or --help in time. " +
			"Check it in a terminal, update it if needed and try again.", 1}
	case errors.Is(err, tracking.ErrConflict):
		return problem{"run_conflict", "The card changed since the review. Review the run again.", 6}
	}
	return dispatchRefusal(err, name, true)
}

var (
	reopenWorktree = problem{"reopen_worktree",
		"The conversation's directory is no longer a worktree of this project, so Shipit will not resume it there.", 4}
	reopenPhase = problem{"reopen_phase", "Shipit could not verify the reviewed phase. Review the resume again.", 4}
)

// manualHarness preserves the configured interactive preference of the
// original phase names when the flow leaves the harness unspecified.
func (session overviewSession) manualHarness(owner project.ID, phase tracking.Phase) overview.Harness {
	role := map[tracking.Phase]string{
		tracking.PhaseBacklog: "investigate", tracking.PhaseShaping: "shape",
		tracking.PhaseBuild: "build", tracking.PhaseQA: "qa",
	}[phase]
	settings, _ := session.settings.Project(owner)
	if settings.Roles[role].Harness == config.Codex {
		return overview.Codex
	}
	return overview.Claude
}

// configHarness is the configuration's name for a dispatch harness.
func configHarness(h overview.Harness) config.Harness {
	if h == overview.Codex {
		return config.Codex
	}
	return config.ClaudeCode
}

// launchProfile summarizes the project's launch settings for a phase's
// sessions in a harness, for the panel and the reviews.
func (session overviewSession) launchProfile(owner project.ID, h overview.Harness, phase tracking.Phase) string {
	return session.settings.Launch(owner, configHarness(h), string(phase)).Summary()
}

// launchCardTools refuses a launch whose profile sets shipit_mcp for a
// harness that cannot take the server.
func launchCardTools(name string) problem {
	return problem{"launch_card_tools", name + " cannot take the Shipit MCP server that shipit_mcp enables in the project's launch settings: " +
		"its help does not offer --mcp-config. Upgrade " + name + ", or remove shipit_mcp from launch in config.json.", 4}
}

// launchCardServer refuses a launch whose profile sets shipit_mcp for a
// server that no command line can register. The harness is not at fault.
func launchCardServer(name string) problem {
	return problem{"launch_card_server", "Shipit cannot register the Shipit MCP server that shipit_mcp enables in the project's launch settings, so " +
		name + " was not started: the path of the Shipit executable or of its configuration or runtime directory is not an absolute path of plain text, " +
		"or the session's skill name is not plain text. Install Shipit and keep its directories under paths without such bytes, " +
		"or remove shipit_mcp from launch in config.json.", 4}
}

// launchOptions are the resolved launch settings of a session, once every
// configured extra directory is an existing directory.
func launchOptions(settings config.Config, owner project.ID, h overview.Harness, phase tracking.Phase) (harness.LaunchOptions, error) {
	profile := settings.Launch(owner, configHarness(h), string(phase))
	if missing := profile.MissingDir(); missing != "" {
		return harness.LaunchOptions{}, problem{"launch_directory", "The extra directory " + missing + " configured for " + h.Name() +
			" is missing or not a directory. Restore it, or change it with shipit project launch set or unset.", 4}
	}
	return harness.LaunchOptions{Model: profile.Model, Effort: profile.Effort, Permission: profile.Permission,
		Sandbox: profile.Sandbox, Approval: profile.Approval, AddDirs: profile.AddDirs}, nil
}

// foregroundServer registers the card server for a session this process
// starts itself, when the session's launch profile sets shipit_mcp: the
// running executable, asking the daemon that client asks, without a
// credential, reading the configuration this process read. The actor is
// the session's skill, and its harness without one. A session the daemon
// starts gets its server from the daemon.
func foregroundServer(settings config.Config, client daemon.Client, configFile string, owner project.ID, task tracking.TaskID, h overview.Harness,
	phase tracking.Phase, skill string) (harness.CardServer, error) {
	if !settings.Launch(owner, configHarness(h), string(phase)).ShipitMCP {
		return harness.CardServer{}, nil
	}
	self, err := overviewExecutable()
	if err != nil {
		return harness.CardServer{}, problem{"launch_executable", "Shipit could not find its own executable, which the Shipit MCP server of " +
			h.Name() + " runs, so " + h.Name() + " was not started. Try again.", 1}
	}
	actor := string(h)
	if skill != "" {
		actor = skill
	}
	server := harness.CardServer{Executable: self, RuntimeDir: client.RuntimeDir, ProjectID: string(owner), TaskID: string(task), Actor: actor}
	if configFile != "" {
		server.ConfigDir = filepath.Dir(configFile)
	}
	if server.Check() != nil {
		return harness.CardServer{}, launchCardServer(h.Name())
	}
	return server, nil
}

// overviewExecutable is the path of the running Shipit executable.
var overviewExecutable = os.Executable

// foregroundCardTools refuses a session whose server Claude Code cannot
// take. It asks only once the harness itself was found.
func foregroundCardTools(ctx context.Context, h overview.Harness, launch harness.LaunchOptions) error {
	if launch.MCP.Registered() && h == overview.Claude && !harness.ClaudeMCPConfigSupported(ctx) {
		return launchCardTools(h.Name())
	}
	return nil
}

// dispatchCheck tells the overview up front, without side effects, where
// the harness for a project's tasks would start and why it cannot: the
// project has no registered repository that Shipit can verify, or the
// harness is not on PATH. runDispatch re-checks both before it launches.
func (session overviewSession) dispatchCheck(owner project.ID, h overview.Harness) (string, string) {
	root, reason := session.dispatchRoot(owner)
	if reason != "" {
		return "", reason
	}
	if path, err := exec.LookPath(string(h)); err != nil || !filepath.IsAbs(path) {
		return homeDir(root), h.Name() + " is not on PATH. Install it or add it to PATH, or press h to switch."
	}
	return homeDir(root), ""
}

func (session overviewSession) dispatchRoot(owner project.ID) (string, string) {
	return session.targets.get(owner, func() (string, string) {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		return dispatchWorktree(ctx, session.client, owner)
	})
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

// codexKeys remembers whether the codex on PATH starts with its agents key
// unbound (harness.CodexAgentsKeyOffSupported), so the panel probes it once
// and the next launch agrees with what the panel said.
type codexKeys struct {
	mu      sync.Mutex
	checked bool
	off     bool
}

// codexKeysKept is the panel's note for a Codex that refuses the override.
const codexKeysKept = "This Codex does not accept Shipit's keymap override, so its agents key still opens Codex's own agents view."

func (k *codexKeys) agentsKeyOff() bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	if !k.checked {
		k.off, k.checked = harness.CodexAgentsKeyOffSupported(context.Background()), true
	}
	return k.off
}

func (k *codexKeys) clear() {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.checked = false
}

// note says when a Codex session starts with its agents key bound. A
// Codex that is not on PATH has its own reason in the panel.
func (k *codexKeys) note(h overview.Harness) string {
	if path, err := exec.LookPath(string(h)); h != overview.Codex || err != nil || !filepath.IsAbs(path) || k.agentsKeyOff() {
		return ""
	}
	return codexKeysKept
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

func (session overviewSession) projectSkill(view tracking.FlowView, phase tracking.Phase, h overview.Harness, name string) (skills.Document, bool, error) {
	root, _ := session.dispatchRoot(view.ProjectID)
	doc, err := phaseSkillDocument(view, phase, name, session.configFile)
	return doc, err == nil && root != "" && doc.Current(root, skills.Target(h)), err
}

func phaseSkillDocument(view tracking.FlowView, phase tracking.Phase, name, configFile string) (skills.Document, error) {
	var source skills.Source
	switch view.Source {
	case "repository":
		if view.Repository == nil || !filepath.IsAbs(view.RepositoryRoot) || !view.PhaseTrusted(string(phase)) {
			return skills.Document{}, errors.New("Accept the current repository flow with shipit flow accept.")
		}
		source = skills.Source{Directory: view.RepositoryRoot, Digests: view.Repository.Files}
	case "user":
		source.Directory = filepath.Dir(configFile)
	}
	for _, p := range view.Definition.Phases {
		if p.Name == string(phase) && p.Skills[name] != "" {
			return source.Skill(name, p.Skills[name])
		}
	}
	return skills.Document{}, errors.New("The skill is no longer declared for this phase.")
}

// harnessStores opens the Claude and Codex stores. SHIPIT_CLAUDE_CONFIG_DIR
// and SHIPIT_CODEX_HOME name them explicitly; otherwise CLAUDE_CONFIG_DIR
// and CODEX_HOME, else ~/.claude and ~/.codex. Each keeps what it read of a
// transcript while the transcript is unchanged.
func harnessStores(getenv func(string) string) (*conversations.Claude, *conversations.Codex) {
	return conversations.NewClaude(conversations.StoreRoot(getenv, "SHIPIT_CLAUDE_CONFIG_DIR", "CLAUDE_CONFIG_DIR", ".claude")),
		conversations.NewCodex(conversations.StoreRoot(getenv, "SHIPIT_CODEX_HOME", "CODEX_HOME", ".codex"))
}

// conversationFinder finds a task's conversations in the Claude and Codex
// stores: transcripts recorded in a worktree Git lists for the project's
// registered repository, and the transcripts of the daemon's own runs in
// the project's run checkouts, which Git stops listing once a run's
// workspace is released. A conversation a person started in a run checkout
// is not listed.
func (session overviewSession) conversationFinder(claude *conversations.Claude, codex *conversations.Codex) overview.ConversationFinder {
	sources := []conversations.Source{claude, codex}
	return func(ctx context.Context, owner project.ID, task tracking.TaskID) ([]conversations.Conversation, error) {
		dirs, err := projectDirs(ctx, session.client, owner)
		if err != nil {
			return nil, err
		}
		// Harnesses record the physical directory. An unresolved data
		// directory leaves a relative root, which matches no transcript.
		physical, _ := filepath.EvalSymlinks(session.dataDir)
		roots := []string{daemon.RunCheckoutRoot(session.dataDir, owner), daemon.RunCheckoutRoot(physical, owner)}
		dirs = slices.DeleteFunc(dirs, func(dir string) bool {
			return daemon.IsRunCheckout(session.dataDir, owner, dir) || daemon.IsRunCheckout(physical, owner, dir)
		})
		return conversations.Find(ctx, sources, conversations.Query{Task: string(task), Dirs: dirs, RunRoots: roots})
	}
}

// projectDirs lists the worktrees Git lists for the project's registered
// repository, as listed and resolved: harnesses record the physical
// directory, and Git lists the path the worktree was added at.
func projectDirs(ctx context.Context, client daemon.Client, owner project.ID) ([]string, error) {
	repository, err := client.GetProjectRepository(ctx, owner)
	if err != nil {
		return nil, err
	}
	listed, err := project.ListedWorktrees(ctx, project.Identity{ID: owner, CommonDir: repository.CommonDir})
	if err != nil {
		return nil, err
	}
	dirs := listed
	for _, dir := range listed {
		if resolved, err := filepath.EvalSymlinks(dir); err == nil {
			dirs = append(dirs, resolved)
		}
	}
	slices.Sort(dirs)
	return slices.Compact(dirs), nil
}

// runDispatch starts a fresh interactive harness session in a worktree of
// the task's project, as if the person had started it there, and shows it
// in this terminal until the person detaches from it or it exits. It
// resolves the directory again and refuses one that is no longer the
// reviewed directory. With a background host the daemon starts the session
// and keeps a record of it; in the foreground this process starts it and
// nothing is recorded. Neither starts a daemon execution.
func checkDispatch(ctx context.Context, client daemon.Client, settings config.Config, request overview.Dispatch, configFile string, owned bool) (string, harness.LaunchOptions, error) {
	name := request.Harness.Name()
	root, reason := dispatchWorktree(ctx, client, request.ProjectID)
	if reason != "" {
		return "", harness.LaunchOptions{}, problem{"dispatch_worktree", reason, 4}
	}
	if homeDir(root) != request.Dir {
		return "", harness.LaunchOptions{}, problem{"dispatch_worktree", "The project's directory changed since the review. Review the dispatch again.", 4}
	}
	if request.SkillDigest != "" {
		view, err := client.Flow(ctx, request.ProjectID, "")
		if owned && errors.Is(err, daemon.ErrUnavailable) {
			return "", harness.LaunchOptions{}, dispatchDaemon(name)
		}
		doc, skillErr := phaseSkillDocument(view, request.Phase, request.Skill, configFile)
		if err != nil || skillErr != nil || doc.Digest() != request.SkillDigest ||
			!request.Inline && !doc.Current(root, skills.Target(request.Harness)) {
			return "", harness.LaunchOptions{}, problem{"dispatch_skill", "The phase skill changed since review. Review the dispatch again.", 4}
		}
	}
	launch, err := launchOptions(settings, request.ProjectID, request.Harness, request.Phase)
	return root, launch, err
}

func runDispatch(ctx context.Context, client daemon.Client, settings config.Config, host sessionhost.Host, codex *codexKeys, request overview.Dispatch, configFile string) (sessionhost.Session, sessionhost.Ending, error) {
	name := request.Harness.Name()
	remote, owned := host.(daemonHost)
	root, launch, err := checkDispatch(ctx, client, settings, request, configFile, owned)
	if err != nil {
		return sessionhost.Session{}, sessionhost.Exited, err
	}
	if owned {
		return remote.start(ctx, name, daemon.DispatchRequest{ProjectID: request.ProjectID, TaskID: request.TaskID,
			Harness: string(request.Harness), Kind: tracking.DispatchKindDispatch, Phase: request.Phase, Skill: request.Skill,
			Prompt: request.Prompt, Dir: root, DispatchToken: request.Token})
	}
	if launch.MCP, err = foregroundServer(settings, client, configFile, request.ProjectID, request.TaskID, request.Harness, request.Phase, request.Skill); err != nil {
		return sessionhost.Session{}, sessionhost.Exited, err
	}
	// A Claude that takes --session-id starts the conversation under an ID
	// Shipit chose, so the running session maps to its transcript.
	conversation := ""
	if request.Harness == overview.Claude && harness.ClaudeSessionIDSupported(ctx) {
		conversation = harness.NewSessionID()
	}
	cmd, err := harness.DispatchCommand(string(request.Harness), root, request.Prompt, conversation,
		request.Harness == overview.Codex && codex.agentsKeyOff(), launch)
	if err != nil {
		return sessionhost.Session{}, sessionhost.Exited, problem{"dispatch_cli", name + " is not on PATH. Install it or add it to PATH, then try again.", 1}
	}
	if err := foregroundCardTools(ctx, request.Harness, launch); err != nil {
		return sessionhost.Session{}, sessionhost.Exited, err
	}
	kind := request.Skill
	if kind == "" {
		kind = "custom"
	}
	return startSession(ctx, host, name, sessionhost.Spec{Dir: root, Argv: cmd.Args, Env: cmd.Env,
		Labels: sessionhost.Labels{Project: string(request.ProjectID), Task: string(request.TaskID), Harness: string(request.Harness), Kind: kind,
			Phase: string(request.Phase), Conversation: conversation, DispatchToken: request.Token}})
}

// runReopen resumes one of a task's harness conversations in a new
// session in its directory, once Git confirms that the directory is still
// a worktree of the task's project. With a background host the daemon
// starts the session and keeps a record of it. It starts no daemon
// execution.
func runReopen(ctx context.Context, client daemon.Client, settings config.Config, host sessionhost.Host, codex *codexKeys, request overview.Reopen, configFile string) (sessionhost.Session, sessionhost.Ending, error) {
	c := request.Conversation
	name := overview.Harness(c.Harness).Name()
	if _, err := project.VerifyWorktree(ctx, request.ProjectID, c.Dir); err != nil {
		return sessionhost.Session{}, sessionhost.Exited, reopenWorktree
	}
	launch, err := launchOptions(settings, request.ProjectID, overview.Harness(c.Harness), request.Phase)
	if err != nil {
		return sessionhost.Session{}, sessionhost.Exited, err
	}
	if remote, owned := host.(daemonHost); owned {
		return remote.start(ctx, name, daemon.DispatchRequest{ProjectID: request.ProjectID, TaskID: request.TaskID, Harness: c.Harness,
			Kind: tracking.DispatchKindResume, Phase: request.Phase, Conversation: c.ID, Dir: c.Dir})
	}
	if launch.MCP, err = foregroundServer(settings, client, configFile, request.ProjectID, request.TaskID, overview.Harness(c.Harness), request.Phase, ""); err != nil {
		return sessionhost.Session{}, sessionhost.Exited, err
	}
	cmd, err := harness.ResumeCommand(c.Harness, c.Dir, c.ID, c.Harness == string(overview.Codex) && codex.agentsKeyOff(), launch)
	if err != nil {
		return sessionhost.Session{}, sessionhost.Exited, problem{"dispatch_cli", name + " is not on PATH. Install it or add it to PATH, then try again.", 1}
	}
	if err := foregroundCardTools(ctx, overview.Harness(c.Harness), launch); err != nil {
		return sessionhost.Session{}, sessionhost.Exited, err
	}
	task, err := client.GetTask(ctx, request.ProjectID, request.TaskID)
	if err != nil || task.Phase != request.Phase {
		return sessionhost.Session{}, sessionhost.Exited, reopenPhase
	}
	return startSession(ctx, host, name, sessionhost.Spec{Dir: c.Dir, Argv: cmd.Args, Env: cmd.Env,
		Labels: sessionhost.Labels{Project: string(request.ProjectID), Task: string(request.TaskID), Harness: c.Harness, Kind: "resume",
			Phase: string(task.Phase), Conversation: c.ID}})
}

// startSession starts a harness session and shows it in this terminal
// until the person detaches from it or it exits.
func startSession(ctx context.Context, host sessionhost.Host, name string, spec sessionhost.Spec) (sessionhost.Session, sessionhost.Ending, error) {
	task := spec.Labels.Task
	spec.Title = "task " + task[:min(8, len(task))] + " · " + name
	started, err := host.Start(ctx, spec)
	if err != nil {
		return sessionhost.Session{}, sessionhost.Exited, problem{"dispatch_start", "Shipit could not start a session for " + name + ". Check tmux and try again.", 1}
	}
	ending, err := host.Attach(ctx, started.ID, terminal)
	var exit *sessionhost.ExitError
	switch {
	case errors.As(err, &exit) && exit.Code < 0:
		err = problem{"dispatch_signal", name + " was stopped by a signal.", 1}
	case errors.As(err, &exit):
		err = problem{"dispatch_exit", fmt.Sprintf("%s exited with status %d.", name, exit.Code), 1}
	case err != nil:
		err = problem{"dispatch_start", name + " could not start. Check the executable on PATH.", 1}
	}
	return started, ending, err
}

// sessionLauncher is the internal command tmux runs for a background
// session: shipit session-exec <launch file>.
const sessionLauncher = "session-exec"

// sessionLaunch runs the harness of a background session in its tmux pane
// and exits with its status (see sessionhost.Launch).
type sessionLaunch string

func (path sessionLaunch) run(stderr io.Writer) int {
	err := sessionhost.Launch(string(path), terminal)
	var exit *sessionhost.ExitError
	switch {
	case errors.As(err, &exit) && exit.Code < 0:
		return 128 + int(exit.Signal)
	case errors.As(err, &exit):
		return exit.Code
	case err != nil:
		_, _ = fmt.Fprintln(stderr, "shipit: the session could not start.")
		return 1
	}
	return 0
}
