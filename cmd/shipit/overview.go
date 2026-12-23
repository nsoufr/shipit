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
	"golang.org/x/term"
)

var overviewTerminal = problem{"overview_terminal", "Open overview in a foreground terminal with terminal input and output.", 4}

type overviewSession struct {
	owner          project.ID
	watchCurrent   bool
	client         daemon.Client
	settings       config.Config
	configFile     string
	dataDir        string
	targets        *dispatchTargets
	projectTargets *dispatchTargets
	codex          *codexKeys
	runtime        string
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
		targets: &dispatchTargets{}, projectTargets: &dispatchTargets{}, codex: &codexKeys{}, runtime: runtime}, nil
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
	model.SetProjectDispatchCheck(session.projectDispatchCheck)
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
	for {
		size, err := foregroundSize(int(os.Stdin.Fd()))
		if err != nil {
			return overviewTerminal
		}
		program := tea.NewProgram(model, tea.WithContext(ctx), tea.WithInput(os.Stdin), tea.WithOutput(output),
			tea.WithWindowSize(int(size.Col), int(size.Row)), tea.WithoutSignalHandler())
		_, err = program.Run()
		request, dispatch, attach, reopen := model.Handoff(), model.Dispatch(), model.Reattach(), model.Reopen()
		if err != nil || ctx.Err() != nil || request.RunID == "" && dispatch.ProjectID == "" && attach.ID == "" && reopen.Conversation.ID == "" {
			return errors.Join(ctx.Err(), err)
		}
		ending := sessionhost.Exited
		switch {
		case dispatch.ProjectID != "":
			attach, ending, err = runDispatch(ctx, session.client, session.settings, host, session.codex, dispatch, session.configFile)
			// The next view resolves the directory and checks Codex again.
			session.targets.clear()
			session.projectTargets.clear()
			session.codex.clear()
		case reopen.Conversation.ID != "":
			attach, ending, err = session.reopenConversation(ctx, host, reopen)
			session.codex.clear()
		case attach.ID != "":
			ending, err = host.Attach(ctx, attach.ID, terminal)
			if err != nil {
				err = problem{"session_attach", "Shipit could not show the session. Check that tmux is on PATH.", 1}
			}
		default:
			review := tracking.NativeOpenReview{TaskRevision: request.Revision, LastAttempt: request.Last}
			_, err = runNativeTerminal(ctx, session.client, request.ProjectID, request.TaskID, request.RunID, &review)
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
		model.ReturnFromNative(err, known.Message)
	}
}

func (session overviewSession) reopenConversation(ctx context.Context, host sessionhost.Host, request overview.Reopen) (sessionhost.Session, sessionhost.Ending, error) {
	if request.TaskID == "" {
		if _, err := session.client.GetProjectRepository(ctx, request.ProjectID); err != nil {
			return sessionhost.Session{}, sessionhost.Exited, problem{"reopen_worktree",
				"Shipit could not verify the conversation's registered project repository.", 4}
		}
	}
	return runReopen(ctx, session.client, session.settings, host, session.codex, request)
}

// terminal is the person's terminal, which sessions are shown in.
var terminal = sessionhost.Terminal{In: os.Stdin, Out: os.Stdout, Err: os.Stderr}

// backgroundUnavailable is the overview's note without tmux.
const backgroundUnavailable = "Background sessions need tmux; dispatch runs in the foreground."

// sessionHost keeps dispatched sessions running in the background on
// Shipit's own tmux server in the runtime directory when tmux is usable,
// and otherwise runs them in the foreground.
func (session overviewSession) sessionHost(model *overview.Model) sessionhost.Host {
	host, background := interactiveSessionHost(session.runtime)
	if background == nil {
		model.SetSessions(nil, backgroundUnavailable)
	} else {
		model.SetSessions(background, "")
	}
	return host
}

func interactiveSessionHost(runtime string) (sessionhost.Host, *sessionhost.Tmux) {
	self, _ := os.Executable()
	tmux := sessionhost.NewTmux(runtime, []string{self, sessionLauncher})
	if tmux.Available() != nil {
		return sessionhost.NewForeground(), nil
	}
	return tmux, tmux
}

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

// dispatchCheck tells the overview up front, without side effects, where
// the harness for a project's tasks would start and why it cannot: the
// project has no registered repository that Shipit can verify, or the
// harness is not on PATH. runDispatch re-checks both before it launches.
func (session overviewSession) dispatchCheck(owner project.ID, h overview.Harness) (string, string) {
	root, reason := session.dispatchRoot(owner)
	return checkDispatchHarness(root, reason, h)
}

func (session overviewSession) projectDispatchCheck(owner project.ID, h overview.Harness) (string, string) {
	root, reason := session.projectTargets.get(owner, func() (string, string) {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		root, err := resolveDispatchWorktree(ctx, session.client, owner, true)
		return root, dispatchWorktreeReason(err)
	})
	return checkDispatchHarness(root, reason, h)
}

func checkDispatchHarness(root, reason string, h overview.Harness) (string, string) {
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
	root, err := resolveDispatchWorktree(ctx, client, owner, false)
	return root, dispatchWorktreeReason(err)
}

func dispatchWorktreeReason(err error) string {
	if err == nil {
		return ""
	}
	var known problem
	if errors.As(err, &known) {
		return known.Message
	}
	return "Shipit could not read this project's registered repository. Check that the daemon is running."
}

// A project session always requires a registered repository, including
// when the current worktree has the same identity as the selected project.
func resolveDispatchWorktree(ctx context.Context, client daemon.Client, owner project.ID, requireRegistered bool) (string, error) {
	current, _ := project.DiscoverWorktree(ctx, "")
	if !requireRegistered && current.Root != "" && current.ID == owner {
		return current.Root, nil
	}
	repository, err := client.GetProjectRepository(ctx, owner)
	if errors.Is(err, tracking.ErrNotFound) {
		return "", problem{"dispatch_worktree", "This project has no registered repository. Run shipit init in its Git worktree.", 4}
	}
	if err != nil {
		return "", err
	}
	if current.Root != "" && current.ID == owner && current.CommonDir == repository.CommonDir {
		return current.Root, nil
	}
	tree, err := project.RegisteredWorktree(ctx, project.Identity{ID: owner, CommonDir: repository.CommonDir})
	if err == nil {
		return tree.Root, nil
	}
	location := repository.CommonDir
	if filepath.Base(location) == ".git" {
		location = filepath.Dir(location)
	}
	name := filepath.Base(location) + "'s registered repository at " + homeDir(location)
	if errors.Is(err, project.ErrPath) {
		return "", problem{"dispatch_worktree", name + " is missing. Restore it there to dispatch.", 4}
	}
	return "", problem{"dispatch_worktree", name + " has no working tree that Git confirms. Restore one to dispatch.", 4}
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
// stores, among transcripts recorded in a worktree Git lists for the
// project's registered repository.
func (session overviewSession) conversationFinder(claude *conversations.Claude, codex *conversations.Codex) overview.ConversationFinder {
	sources := []conversations.Source{claude, codex}
	return func(ctx context.Context, owner project.ID, task tracking.TaskID) ([]conversations.Conversation, error) {
		dirs, err := projectDirs(ctx, session.client, owner)
		if err != nil {
			return nil, err
		}
		physical, _ := filepath.EvalSymlinks(session.dataDir)
		dirs = slices.DeleteFunc(dirs, func(dir string) bool {
			return daemon.IsRunCheckout(session.dataDir, owner, dir) || daemon.IsRunCheckout(physical, owner, dir)
		})
		query := conversations.Query{Task: string(task), Dirs: dirs}
		if task == "" {
			query.Project = string(owner)
		}
		return conversations.Find(ctx, sources, query)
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
// reviewed directory. It records nothing and starts no daemon execution.
func runDispatch(ctx context.Context, client daemon.Client, settings config.Config, host sessionhost.Host, codex *codexKeys, request overview.Dispatch, configFile string) (sessionhost.Session, sessionhost.Ending, error) {
	spec, err := prepareDispatch(ctx, client, settings, codex, request, configFile)
	if err != nil {
		return sessionhost.Session{}, sessionhost.Exited, err
	}
	return startSession(ctx, host, request.Harness.Name(), spec, terminal)
}

func prepareDispatch(ctx context.Context, client daemon.Client, settings config.Config, codex *codexKeys, request overview.Dispatch, configFile string) (sessionhost.Spec, error) {
	name := request.Harness.Name()
	projectSession := request.TaskID == ""
	root, err := resolveDispatchWorktree(ctx, client, request.ProjectID, projectSession)
	if err != nil {
		if projectSession {
			return sessionhost.Spec{}, projectDispatchError(ctx, err)
		}
		return sessionhost.Spec{}, problem{"dispatch_worktree", dispatchWorktreeReason(err), 4}
	}
	if homeDir(root) != request.Dir {
		return sessionhost.Spec{}, problem{"dispatch_worktree", "The project's directory changed since the review. Review the dispatch again.", 4}
	}
	if request.SkillDigest != "" {
		view, err := client.Flow(ctx, request.ProjectID, "")
		if err != nil && projectSession {
			return sessionhost.Spec{}, projectDispatchError(ctx, err)
		}
		doc, skillErr := phaseSkillDocument(view, request.Phase, request.Skill, configFile)
		if err != nil || skillErr != nil || doc.Digest() != request.SkillDigest ||
			!request.Inline && !doc.Current(root, skills.Target(request.Harness)) {
			return sessionhost.Spec{}, problem{"dispatch_skill", "The phase skill changed since review. Review the dispatch again.", 4}
		}
	}
	launch, err := launchOptions(settings, request.ProjectID, request.Harness, request.Phase)
	if err != nil {
		return sessionhost.Spec{}, err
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
		return sessionhost.Spec{}, problem{"dispatch_cli", name + " is not on PATH. Install it or add it to PATH, then try again.", 1}
	}
	kind := request.Skill
	if kind == "" {
		kind = "custom"
	}
	return sessionhost.Spec{Dir: root, Argv: cmd.Args, Env: cmd.Env, Title: request.ProjectName,
		Labels: sessionhost.Labels{Project: string(request.ProjectID), Task: string(request.TaskID), Harness: string(request.Harness), Kind: kind,
			Phase: string(request.Phase), Conversation: conversation, DispatchToken: request.Token}}, nil
}

// runReopen resumes one of a task's harness conversations in a new
// session in its directory, once Git confirms that the directory is still
// a worktree of the task's project. It records nothing and starts no
// daemon execution.
func runReopen(ctx context.Context, client daemon.Client, settings config.Config, host sessionhost.Host, codex *codexKeys, request overview.Reopen) (sessionhost.Session, sessionhost.Ending, error) {
	c := request.Conversation
	name := overview.Harness(c.Harness).Name()
	if _, err := project.VerifyWorktree(ctx, request.ProjectID, c.Dir); err != nil {
		return sessionhost.Session{}, sessionhost.Exited, problem{"reopen_worktree",
			"The conversation's directory is no longer a worktree of this project, so Shipit will not resume it there.", 4}
	}
	launch, err := launchOptions(settings, request.ProjectID, overview.Harness(c.Harness), request.Phase)
	if err != nil {
		return sessionhost.Session{}, sessionhost.Exited, err
	}
	cmd, err := harness.ResumeCommand(c.Harness, c.Dir, c.ID, c.Harness == string(overview.Codex) && codex.agentsKeyOff(), launch)
	if err != nil {
		return sessionhost.Session{}, sessionhost.Exited, problem{"dispatch_cli", name + " is not on PATH. Install it or add it to PATH, then try again.", 1}
	}
	if request.TaskID != "" {
		task, err := client.GetTask(ctx, request.ProjectID, request.TaskID)
		if err != nil || task.Phase != request.Phase {
			return sessionhost.Session{}, sessionhost.Exited, problem{"reopen_phase", "Shipit could not verify the reviewed phase. Review the resume again.", 4}
		}
	}
	return startSession(ctx, host, name, sessionhost.Spec{Dir: c.Dir, Argv: cmd.Args, Env: cmd.Env, Title: request.ProjectName,
		Labels: sessionhost.Labels{Project: string(request.ProjectID), Task: string(request.TaskID), Harness: c.Harness, Kind: "resume",
			Phase: string(request.Phase), Conversation: c.ID}}, terminal)
}

// startSession starts a harness session and shows it in this terminal
// until the person detaches from it or it exits.
func startSession(ctx context.Context, host sessionhost.Host, name string, spec sessionhost.Spec, term sessionhost.Terminal) (sessionhost.Session, sessionhost.Ending, error) {
	task := spec.Labels.Task
	if task != "" {
		spec.Title = "task " + task[:min(8, len(task))] + " · " + name
	} else {
		projectTitle := spec.Title
		if projectTitle == "" {
			owner := spec.Labels.Project
			projectTitle = "project " + owner[:min(8, len(owner))]
		}
		spec.Title = projectTitle + " · " + spec.Labels.Kind
	}
	started, err := host.Start(ctx, spec)
	if err != nil {
		return sessionhost.Session{}, sessionhost.Exited, problem{"dispatch_start", "Shipit could not start a session for " + name + ". Check tmux and try again.", 1}
	}
	ending, err := host.Attach(ctx, started.ID, term)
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
