package daemon

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/flow"
	"github.com/contribyard/shipit/internal/harness"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/sessionhost"
	"github.com/contribyard/shipit/internal/tracking"
)

// The daemon owns the background sessions the overview dispatches: it
// starts them, records them and ends them. Flow credentials are granted
// none of these methods.
const (
	dispatchStart = "dispatch.start"
	dispatchEnd   = "dispatch.end"
	dispatchList  = "dispatch.list"

	// MaxDispatchPrompt bounds the initial prompt of a dispatch, with or
	// without a skill: a single argument, in bytes below Linux's 128 KiB
	// limit on one argument.
	MaxDispatchPrompt = 96 << 10

	// dispatchBudget bounds one request on both sides: the daemon asks
	// Git, probes the harness and runs tmux.
	dispatchBudget = 30 * time.Second
	// dispatchWatchInterval is how often the daemon looks at tmux while
	// dispatch records are open.
	dispatchWatchInterval = 2 * time.Second
	// dispatchHostTimeout bounds one question to tmux: its sessions, or
	// the end of one.
	dispatchHostTimeout = 5 * time.Second
	// dispatchStartTimeout bounds the start of one session in tmux.
	dispatchStartTimeout = 10 * time.Second
	// maxDispatchRequests is how many starts and ends the daemon works on
	// or keeps waiting at once, well under its request slots, so a tmux
	// that does not answer never holds them all.
	maxDispatchRequests = 4
	// dispatchAbsentLooks is how many looks at tmux must miss the session
	// of an uncertain start before the daemon stops looking for it.
	dispatchAbsentLooks = 3

	codeDispatchDirectory errorCode = "dispatch_directory"
	codeDispatchHarness   errorCode = "dispatch_harness"
	codeDispatchLaunch    errorCode = "dispatch_launch"
	codeDispatchHost      errorCode = "dispatch_host"
	codeDispatchTmux      errorCode = "dispatch_tmux"
	codeDispatchPrompt    errorCode = "dispatch_prompt"
	codeDispatchBusy      errorCode = "dispatch_busy"
	codeDispatchCardTools errorCode = "dispatch_card_tools"
	// codeDispatchCardServer names ErrDispatchCardServer.
	codeDispatchCardServer errorCode = "dispatch_card_server"
)

var (
	// ErrDispatchDirectory is a directory Git does not confirm as the top
	// level of a working tree of the project.
	ErrDispatchDirectory = errors.New("dispatch directory is not a working tree of the project")
	// ErrDispatchHarness is a harness the daemon cannot start from its PATH.
	ErrDispatchHarness = errors.New("dispatch harness is not on the daemon's PATH")
	// ErrDispatchLaunch is a configured extra directory that is missing.
	ErrDispatchLaunch = errors.New("dispatch launch settings name a missing directory")
	// ErrDispatchHost is a tmux that could not start or end the session.
	ErrDispatchHost = errors.New("daemon could not start or end the session")
	// ErrDispatchTmux is an ErrDispatchHost whose reason is known: the
	// daemon has no tmux 3 or later on its PATH, or cannot use it.
	ErrDispatchTmux = fmt.Errorf("%w: tmux is missing or unusable for the daemon", ErrDispatchHost)
	// ErrDispatchPrompt is a prompt longer than MaxDispatchPrompt.
	ErrDispatchPrompt = errors.New("dispatch prompt is longer than a session can start with")
	// ErrDispatchBusy is a start or an end refused because the daemon is
	// already working on maxDispatchRequests of them.
	ErrDispatchBusy = errors.New("daemon is busy with other dispatch sessions")
	// ErrDispatchCardTools is a launch profile that sets shipit_mcp for a
	// Claude Code whose help does not offer --mcp-config.
	ErrDispatchCardTools = errors.New("the harness cannot take the card server its launch settings enable")
	// ErrDispatchCardServer is a launch profile that sets shipit_mcp for a
	// card server no command line can register: see harness.ErrCardServer.
	// The harness itself may be in order.
	ErrDispatchCardServer = errors.New("the card server its launch settings enable cannot be registered on a command line")
)

func isDispatchMethod(method string) bool {
	return method == dispatchStart || method == dispatchOpenRun || method == dispatchEnd || method == dispatchList
}

// DispatchRequest asks the daemon to start the session of a dispatch or of
// a conversation resume. It names what to start; the daemon derives the
// command, its environment and the launch settings itself.
type DispatchRequest struct {
	Revision  uint64          `json:"revision,omitempty"`
	ProjectID project.ID      `json:"project_id"`
	TaskID    tracking.TaskID `json:"task_id"`
	// Harness is claude or codex.
	Harness string `json:"harness"`
	// Kind is tracking.DispatchKindDispatch or tracking.DispatchKindResume.
	Kind string `json:"kind"`
	// Phase is the phase the person reviewed, whose launch settings apply.
	Phase tracking.Phase `json:"phase"`
	// Skill is the phase skill of a dispatch. A custom prompt has none.
	Skill string `json:"skill,omitempty"`
	// Prompt is the complete initial prompt of a dispatch.
	Prompt string `json:"prompt,omitempty"`
	// Conversation is the conversation a resume reopens.
	Conversation string `json:"conversation,omitempty"`
	Dir          string `json:"dir"`
	// DispatchToken is the token in the prompt's task line.
	DispatchToken string `json:"dispatch_token,omitempty"`
}

// check reports tracking.ErrInvalid for a request that is not one, and
// ErrDispatchPrompt for one whose only fault is the length of its prompt.
func (p DispatchRequest) check() error {
	if !(taskScope{projectScope{p.ProjectID}, p.TaskID}).valid() || !harness.IsNativeAdapter(p.Harness) ||
		!flow.ValidName(string(p.Phase)) || !tracking.ValidDispatchDir(p.Dir) {
		return tracking.ErrInvalid
	}
	uuid := func(id string) bool { return id != "" && harness.NativeSessionID(id) == id }
	switch {
	case p.Kind == tracking.DispatchKindResume && p.Revision == 0 && uuid(p.Conversation) && p.Prompt == "" && p.Skill == "" && p.DispatchToken == "":
		return nil
	case p.Kind != tracking.DispatchKindDispatch || p.Prompt == "" || !utf8.ValidString(p.Prompt) || strings.ContainsRune(p.Prompt, 0) ||
		strings.HasPrefix(p.Prompt, "-") || !uuid(p.DispatchToken) || p.Conversation != "" ||
		p.Skill != "" && !tracking.ValidDispatchSkill(p.Skill):
		return tracking.ErrInvalid
	case len(p.Prompt) > MaxDispatchPrompt:
		return ErrDispatchPrompt
	}
	return nil
}

// kind is the session's kind label: the phase skill, custom or resume.
func (p DispatchRequest) kind() string {
	switch {
	case p.Kind == tracking.DispatchKindResume:
		return "resume"
	case p.Skill == "":
		return "custom"
	}
	return p.Skill
}

// DispatchEnded answers a request to end a session. Record is the dispatch
// record the end closed; a daemon run's session has none.
type DispatchEnded struct {
	Session string                    `json:"session"`
	Record  *tracking.DispatchSession `json:"record,omitempty"`
}

type dispatchEndParams struct {
	Session string `json:"session"`
}

// StartDispatchSession asks the daemon to start the background session of
// a dispatch or a resume and returns its record, which names the session
// on Shipit's tmux server. When the reply is lost the session may exist;
// the same dispatch asked again, with its token, gets that session's record
// and no second session.
func (c Client) StartDispatchSession(ctx context.Context, p DispatchRequest) (tracking.DispatchSession, error) {
	if err := p.check(); err != nil {
		return tracking.DispatchSession{}, err
	}
	return callTracking(ctx, c, dispatchStart, p, func(got tracking.DispatchSession) bool {
		return got.Valid() && got.End == "" && got.ProjectID == p.ProjectID && got.TaskID == p.TaskID && got.Harness == p.Harness &&
			got.Kind == p.Kind && got.Phase == p.Phase && got.Skill == p.Skill && got.DispatchToken == p.DispatchToken &&
			got.Dir == p.Dir && (p.Kind == tracking.DispatchKindDispatch || got.Conversation == p.Conversation)
	}, true)
}

// EndDispatchSession asks the daemon to end a session on Shipit's tmux
// server and close its record. A session that is not running reports
// tracking.ErrNotFound.
func (c Client) EndDispatchSession(ctx context.Context, session string) (DispatchEnded, error) {
	if !tracking.ValidDispatchSessionName(session) {
		return DispatchEnded{}, tracking.ErrInvalid
	}
	return callTracking(ctx, c, dispatchEnd, dispatchEndParams{session}, func(got DispatchEnded) bool {
		return got.Session == session && (got.Record == nil || got.Record.Valid() && got.Record.Session == session && got.Record.End != "")
	}, true)
}

// DispatchSessions lists the daemon's records of a task's dispatch
// sessions, newest first.
func (c Client) DispatchSessions(ctx context.Context, owner project.ID, task tracking.TaskID) (tracking.DispatchSessionList, error) {
	scope := taskScope{projectScope{owner}, task}
	if !scope.valid() {
		return tracking.DispatchSessionList{}, tracking.ErrInvalid
	}
	return callTracking(ctx, c, dispatchList, scope, func(got tracking.DispatchSessionList) bool {
		return len(got.Sessions) <= tracking.MaxDispatchSessions && !slices.ContainsFunc(got.Sessions, func(s tracking.DispatchSession) bool {
			return !s.Valid() || s.ProjectID != owner || s.TaskID != task
		})
	}, false)
}

// dispatchServer is what the daemon asks of Shipit's tmux server.
// Sessions and Kill keep a server that answered apart from one that could
// not be asked, as sessionhost.Tmux does.
type dispatchServer interface {
	Available() error
	Start(ctx context.Context, spec sessionhost.Spec) (sessionhost.Session, error)
	Sessions(ctx context.Context) ([]sessionhost.Session, error)
	Kill(ctx context.Context, id string) error
}

// uncertainStart is a session tmux may have created for a start that
// failed. The daemon ends it when tmux shows it, and stops looking after
// dispatchAbsentLooks looks without it.
type uncertainStart struct {
	sessionhost.Session
	absent int
}

// dispatchSessions starts, records and ends the dispatch sessions on
// Shipit's tmux server. One turn orders every start, end and look at tmux,
// so a record is never closed for a session that is being started. Whoever
// waits for the turn gives up when its context ends, and whoever holds it
// asks tmux only with a deadline, so a tmux that does not answer delays
// the others by a bounded time.
type dispatchSessions struct {
	local      *tracking.Local
	configFile string
	// dirs are the daemon's own directories as the overrides a shipit
	// command inside a session reads.
	dirs []string
	// server is the card server of this daemon, without a card: its
	// executable and its runtime directory.
	server harness.CardServer
	host   dispatchServer
	// verify checks that a run's checkout is still the one the daemon owns.
	// The daemon's resource manager supplies it.
	verify func(context.Context, tracking.RunResources) error
	// gone reports evidence that a tmux server process runs no more.
	gone                      func(pid int) bool
	hostTimeout, startTimeout time.Duration
	// turn holds one token while a start, an end or a look is under way.
	turn chan struct{}
	// slots bound the starts and ends in progress or waiting.
	slots chan struct{}
	// watched are the sessions this daemon process has seen running: it
	// started them or found them live. Only their end is observed.
	watched   map[string]bool
	uncertain []uncertainStart
	// absent counts the looks that missed the unconfirmed session of a run.
	absent map[string]int
	// lost are the records the last look found to be isLost, by session. It
	// is read without the turn.
	lost sync.Map
}

// ownDispatchSessions owns the dispatch sessions of host.
func ownDispatchSessions(local *tracking.Local, host dispatchServer) *dispatchSessions {
	return &dispatchSessions{local: local, host: host, gone: sessionhost.ServerGone, hostTimeout: dispatchHostTimeout,
		startTimeout: dispatchStartTimeout, turn: make(chan struct{}, 1), slots: make(chan struct{}, maxDispatchRequests),
		watched: map[string]bool{}, absent: map[string]int{}}
}

// newDispatchSessions owns dispatch sessions on the tmux server in the
// runtime directory, launched by this executable's session-exec.
func newDispatchSessions(local *tracking.Local, cfg Config) *dispatchSessions {
	self, _ := os.Executable()
	d := ownDispatchSessions(local, sessionhost.NewTmux(cfg.RuntimeDir, []string{self, "session-exec"}))
	d.configFile = cfg.ConfigFile
	d.server = harness.CardServer{Executable: self, ConfigDir: filepath.Dir(cfg.ConfigFile), RuntimeDir: cfg.RuntimeDir}
	d.dirs = []string{"SHIPIT_CONFIG_DIR=" + filepath.Dir(cfg.ConfigFile), "SHIPIT_DATA_DIR=" + cfg.DataDir, "SHIPIT_RUNTIME_DIR=" + cfg.RuntimeDir}
	return d
}

// serve answers one request. A start and an end take one of the few slots
// or are refused at once, and give the slot back within the request's
// budget.
func (d *dispatchSessions) serve(ctx context.Context, r request) (any, errorCode) {
	if r.Method == dispatchList {
		return track(ctx, r.Params, func(p taskScope) (tracking.DispatchSessionList, error) {
			return d.local.DispatchSessions(p.ProjectID, p.TaskID)
		})
	}
	select {
	case d.slots <- struct{}{}:
		defer func() { <-d.slots }()
	default:
		return nil, codeDispatchBusy
	}
	ctx, cancel := context.WithTimeout(ctx, dispatchBudget-ioTimeout)
	defer cancel()
	switch r.Method {
	case dispatchStart:
		return track(ctx, r.Params, func(p DispatchRequest) (tracking.DispatchSession, error) { return d.start(ctx, p) })
	case dispatchOpenRun:
		return track(ctx, r.Params, func(p RunSessionRequest) (tracking.DispatchSession, error) { return d.openRun(ctx, p) })
	}
	return track(ctx, r.Params, func(p dispatchEndParams) (DispatchEnded, error) { return d.end(ctx, p.Session) })
}

// acquire waits for the turn until ctx ends.
func (d *dispatchSessions) acquire(ctx context.Context) error {
	select {
	case d.turn <- struct{}{}:
		return nil
	case <-ctx.Done():
		return errors.Join(ErrDispatchHost, ctx.Err())
	}
}

func (d *dispatchSessions) release() { <-d.turn }

// look asks tmux for the live sessions, within the host timeout.
func (d *dispatchSessions) look(ctx context.Context) ([]sessionhost.Session, error) {
	ctx, cancel := context.WithTimeout(ctx, d.hostTimeout)
	defer cancel()
	return d.host.Sessions(ctx)
}

// kill asks tmux to end a session, within the host timeout.
func (d *dispatchSessions) kill(ctx context.Context, session string) error {
	ctx, cancel := context.WithTimeout(ctx, d.hostTimeout)
	defer cancel()
	return d.host.Kill(ctx, session)
}

// dispatchHarnessName is the harness name shown to people.
func dispatchHarnessName(adapter string) string {
	if adapter == "codex" {
		return "Codex"
	}
	return "Claude"
}

// dispatchEnvironment is a session's environment: the given one, which is
// this process's with what the harness command adds, with the session's
// own directory as PWD and without what sessionhost.Environment removes:
// every SHIPIT_ variable but the directory overrides. Like a phase script,
// a session therefore gets no run-scoped flow credential, no
// released-build token (SHIPIT_BUILD_TOKEN_*) and no other variable the
// daemon reads for itself. The tmux client and server follow the same rule.
func dispatchEnvironment(env []string, dir string) []string {
	kept := slices.DeleteFunc(sessionhost.Environment(env), func(entry string) bool {
		key, _, _ := strings.Cut(entry, "=")
		return key == "PWD" || key == "OLDPWD"
	})
	return append(kept, "PWD="+dir)
}

// environment is dispatchEnvironment with the configuration, data and
// runtime directories this daemon resolved, whether from its flags, its
// environment or the defaults, so a shipit command inside the session
// reaches this daemon and its stores.
func (d *dispatchSessions) environment(env []string, dir string) []string {
	kept := slices.DeleteFunc(dispatchEnvironment(env, dir), func(entry string) bool {
		key, _, _ := strings.Cut(entry, "=")
		return slices.ContainsFunc(d.dirs, func(own string) bool { return strings.HasPrefix(own, key+"=") })
	})
	return append(kept, d.dirs...)
}

// launchOptions are the person's launch settings for a harness in a phase.
// An unreadable configuration leaves the harness's own defaults, as it does
// in the overview. A profile that sets shipit_mcp registers the card server
// of the session's card, without a credential, for actor.
func (d *dispatchSessions) launchOptions(owner project.ID, task tracking.TaskID, name string, phase tracking.Phase, actor string) (harness.LaunchOptions, error) {
	settings, _ := config.Load(d.configFile)
	adapter := config.ClaudeCode
	if name == "codex" {
		adapter = config.Codex
	}
	profile := settings.Launch(owner, adapter, string(phase))
	if profile.MissingDir() != "" {
		return harness.LaunchOptions{}, ErrDispatchLaunch
	}
	options := harness.LaunchOptions{Model: profile.Model, Effort: profile.Effort, Permission: profile.Permission,
		Sandbox: profile.Sandbox, Approval: profile.Approval, AddDirs: profile.AddDirs}
	if profile.ShipitMCP {
		options.MCP = d.server
		options.MCP.ProjectID, options.MCP.TaskID, options.MCP.Actor = string(owner), string(task), actor
		// Refused here by its name: from the harness's command it would
		// read as a harness that is missing or too old.
		if options.MCP.Check() != nil {
			return harness.LaunchOptions{}, ErrDispatchCardServer
		}
	}
	return options, nil
}

// cardTools refuses, with ErrDispatchCardTools, a launch that registers the
// card server for a Claude Code whose help does not offer the option.
func cardTools(ctx context.Context, name string, launch harness.LaunchOptions) error {
	if launch.MCP.Registered() && name == "claude" && !harness.ClaudeMCPConfigSupported(ctx) {
		return ErrDispatchCardTools
	}
	return nil
}

// start checks a request against the daemon's own state, starts the
// session and records it. Until tmux is asked to create the session the
// start follows ctx and ends with it, leaving nothing. From then on it
// does not: it finishes within its own bounds and records the session it
// created, or ends it.
func (d *dispatchSessions) start(ctx context.Context, p DispatchRequest) (tracking.DispatchSession, error) {
	if err := p.check(); err != nil {
		return tracking.DispatchSession{}, err
	}
	task, err := d.local.GetTask(p.ProjectID, p.TaskID)
	if err != nil {
		return tracking.DispatchSession{}, err
	}
	resume := p.Kind == tracking.DispatchKindResume
	if resume && task.Phase != p.Phase {
		return tracking.DispatchSession{}, tracking.ErrConflict
	}
	if _, err := project.VerifyWorktree(ctx, p.ProjectID, p.Dir); err != nil {
		return tracking.DispatchSession{}, ErrDispatchDirectory
	}
	// The actor of a session is its skill, and its harness without one.
	actor := p.Harness
	if p.Skill != "" {
		actor = p.Skill
	}
	launch, err := d.launchOptions(p.ProjectID, p.TaskID, p.Harness, p.Phase, actor)
	if err != nil {
		return tracking.DispatchSession{}, err
	}
	agentsKeyOff := p.Harness == "codex" && harness.CodexAgentsKeyOffSupported(ctx)
	conversation := p.Conversation
	var cmd *exec.Cmd
	if resume {
		cmd, err = harness.ResumeCommand(p.Harness, p.Dir, p.Conversation, agentsKeyOff, launch)
	} else {
		// A Claude that takes --session-id starts the conversation under
		// an ID Shipit chose, so the session maps to its transcript.
		if p.Harness == "claude" && harness.ClaudeSessionIDSupported(ctx) {
			conversation = harness.NewSessionID()
		}
		cmd, err = harness.DispatchCommand(p.Harness, p.Dir, p.Prompt, conversation, agentsKeyOff, launch)
	}
	if err != nil {
		return tracking.DispatchSession{}, errors.Join(ErrDispatchHarness, err)
	}
	if err := cardTools(ctx, p.Harness, launch); err != nil {
		return tracking.DispatchSession{}, err
	}
	spec := sessionhost.Spec{Dir: p.Dir, Argv: cmd.Args, Env: d.environment(cmd.Env, p.Dir),
		Labels: sessionhost.Labels{Project: string(p.ProjectID), Task: string(p.TaskID), Harness: p.Harness, Kind: p.kind(),
			Phase: string(p.Phase), Conversation: conversation, DispatchToken: p.DispatchToken},
		Title: "task " + string(p.TaskID)[:8] + " · " + dispatchHarnessName(p.Harness)}
	if d.host.Available() != nil {
		return tracking.DispatchSession{}, ErrDispatchTmux
	}

	if err := d.acquire(ctx); err != nil {
		return tracking.DispatchSession{}, err
	}
	defer d.release()
	open, err := d.local.OpenDispatchSessions()
	if err != nil {
		return tracking.DispatchSession{}, err
	}
	// tmux gives the new session the name of one that ended, so the ends
	// this daemon can observe are recorded before the name is reused. The
	// look also shows a session an earlier start of this dispatch left.
	live, err := d.look(ctx)
	if err != nil && !errors.Is(err, sessionhost.ErrNoServer) {
		return tracking.DispatchSession{}, errors.Join(ErrDispatchHost, err)
	}
	open = d.conclude(ctx, open, live, err)
	if resume && slices.ContainsFunc(open, func(held tracking.DispatchSession) bool {
		return held.Run != "" && held.Harness == p.Harness && held.Conversation == p.Conversation
	}) {
		return tracking.DispatchSession{}, tracking.ErrRunBusy
	}
	record := tracking.DispatchSession{ProjectID: p.ProjectID, TaskID: p.TaskID, Harness: p.Harness, Kind: p.Kind, Phase: p.Phase,
		Skill: p.Skill, Conversation: conversation, DispatchToken: p.DispatchToken, Dir: p.Dir}
	if earlier, found, err := d.retried(ctx, record, spec.Labels, open, live); found || err != nil {
		return earlier, err
	}
	d.sweep(ctx, open, live, err)
	if ctx.Err() != nil {
		return tracking.DispatchSession{}, errors.Join(ErrDispatchHost, ctx.Err())
	}

	if p.Revision != 0 {
		current, err := d.local.GetTask(p.ProjectID, p.TaskID)
		if err != nil || current.Revision != p.Revision || current.Phase != p.Phase {
			return tracking.DispatchSession{}, tracking.ErrConflict
		}
	}

	// tmux is not interrupted while it creates the session: whether it
	// did would be unknown.
	own := context.WithoutCancel(ctx)
	starting, cancel := context.WithTimeout(own, d.startTimeout)
	started, err := d.host.Start(starting, spec)
	cancel()
	if err != nil {
		if errors.Is(err, sessionhost.ErrUncertain) {
			d.uncertain = append(d.uncertain, uncertainStart{Session: started})
			live, listed := d.look(own)
			d.sweep(own, open, live, listed)
		}
		return tracking.DispatchSession{}, errors.Join(ErrDispatchHost, err)
	}
	record.Session, record.ServerPID = started.ID, started.Server
	recording, cancel := context.WithTimeout(own, d.hostTimeout)
	defer cancel()
	record, err = d.local.RecordDispatchSession(recording, record)
	if err != nil {
		// A session without its record does not keep running: it is ended
		// now, or by the watch once tmux answers.
		if d.kill(own, started.ID) != nil {
			d.uncertain = append(d.uncertain, uncertainStart{Session: started})
		}
		return tracking.DispatchSession{}, err
	}
	d.watched[started.ID] = true
	return record, nil
}

// retried recognises a dispatch this request already started: a session
// with the request's dispatch token and the same project, task, harness,
// phase, skill and directory. It answers with the open record of that
// session, or records the session when an earlier start created it and
// failed before recording it, so asking again never starts a second one.
// A resume has no token and is never recognised.
func (d *dispatchSessions) retried(ctx context.Context, want tracking.DispatchSession, labels sessionhost.Labels,
	open []tracking.DispatchSession, live []sessionhost.Session) (tracking.DispatchSession, bool, error) {
	if want.DispatchToken == "" {
		return tracking.DispatchSession{}, false, nil
	}
	for _, record := range open {
		same := want
		same.ID, same.Session, same.StartedAt, same.Conversation, same.ServerPID = record.ID, record.Session, record.StartedAt, record.Conversation, record.ServerPID
		if record == same {
			return record, true, nil
		}
	}
	for _, session := range live {
		labels.Conversation = session.Labels.Conversation
		if session.Labels != labels || session.Dir != want.Dir ||
			slices.ContainsFunc(open, func(record tracking.DispatchSession) bool { return record.Session == session.ID }) {
			continue
		}
		want.Session, want.Conversation, want.ServerPID = session.ID, session.Labels.Conversation, session.Server
		record, err := d.local.RecordDispatchSession(ctx, want)
		if err != nil {
			return tracking.DispatchSession{}, false, err
		}
		d.uncertain = slices.DeleteFunc(d.uncertain, func(u uncertainStart) bool { return u.ID == session.ID })
		d.watched[session.ID] = true
		return record, true, nil
	}
	return tracking.DispatchSession{}, false, nil
}

// observed is how the end of a session that is gone is recorded.
func (d *dispatchSessions) observed(session string) string {
	if d.watched[session] {
		return tracking.DispatchEndExited
	}
	return tracking.DispatchEndUnobserved
}

// end ends a session on Shipit's tmux server and closes its record. The
// session of a daemon run has no dispatch record and is ended as before.
// When tmux says that the session is not running, its record is closed
// only on the evidence conclude asks for; a tmux that could not be asked
// leaves the record open. The end a person asks for a lost session of a run
// is endLost.
func (d *dispatchSessions) end(ctx context.Context, session string) (DispatchEnded, error) {
	if !tracking.ValidDispatchSessionName(session) {
		return DispatchEnded{}, tracking.ErrInvalid
	}
	if err := d.acquire(ctx); err != nil {
		return DispatchEnded{}, err
	}
	defer d.release()
	switch err := d.kill(ctx, session); {
	case errors.Is(err, sessionhost.ErrNotFound):
		open, failed := d.local.OpenDispatchSessions()
		if failed != nil {
			return DispatchEnded{}, failed
		}
		open = slices.DeleteFunc(open, func(record tracking.DispatchSession) bool { return record.Session != session })
		if len(open) != 0 {
			live, listed := d.look(ctx)
			if kept := d.conclude(ctx, open, live, listed); len(kept) != 0 {
				if isLost(kept[0], listed) {
					return d.endLost(ctx, kept[0])
				}
				return DispatchEnded{}, errors.Join(ErrDispatchHost, err)
			}
		}
		return DispatchEnded{}, tracking.ErrNotFound
	case err != nil:
		return DispatchEnded{}, errors.Join(ErrDispatchHost, err)
	}
	return d.close(ctx, session)
}

// close closes the record, if any, of a session a person ended.
func (d *dispatchSessions) close(ctx context.Context, session string) (DispatchEnded, error) {
	delete(d.watched, session)
	d.lost.Delete(session)
	record, err := d.local.EndDispatchSession(ctx, session, tracking.DispatchEndOverview)
	switch {
	case errors.Is(err, tracking.ErrNotFound):
		return DispatchEnded{Session: session}, nil
	case err != nil:
		return DispatchEnded{}, err
	}
	return DispatchEnded{Session: session, Record: &record}, nil
}

// reconcile closes the open records whose sessions ended and ends the
// sessions of uncertain starts. It asks tmux only while there are any.
func (d *dispatchSessions) reconcile(ctx context.Context) {
	if d.acquire(ctx) != nil {
		return
	}
	defer d.release()
	open, err := d.local.OpenDispatchSessions()
	if err != nil || len(open) == 0 && len(d.uncertain) == 0 {
		return
	}
	live, err := d.look(ctx)
	d.sweep(ctx, d.conclude(ctx, open, live, err), live, err)
}

// conclude closes the open records whose sessions ended and returns the
// others. A record is closed on one of two pieces of evidence: the tmux
// server the session was started on listed its sessions (listed is nil)
// and the session is not among them, or that server's process runs no
// more, also when its ID now belongs to another process. A listing by
// another server process, a tmux that failed or did not answer in time and a
// missing socket alone conclude nothing. A record without a server process
// ID trusts any listing. That of a reopened run was written before its
// session started: tmux showing the session confirms it, and only
// dispatchAbsentLooks answers without the session close it.
func (d *dispatchSessions) conclude(ctx context.Context, open []tracking.DispatchSession, live []sessionhost.Session, listed error) []tracking.DispatchSession {
	server := 0
	if len(live) != 0 {
		server = live[0].Server
	}
	var kept []tracking.DispatchSession
	for _, record := range open {
		own := listed == nil && (record.ServerPID == 0 || record.ServerPID == server)
		starting := record.Run != "" && record.ServerPID == 0
		if own && slices.ContainsFunc(live, func(s sessionhost.Session) bool { return s.ID == record.Session }) {
			d.watched[record.Session] = true
			delete(d.absent, record.Session)
			d.lost.Delete(record.Session)
			if starting {
				record = d.confirm(ctx, record, server)
			}
			kept = append(kept, record)
			continue
		}
		ended := own || d.gone(record.ServerPID)
		if starting {
			ended = d.missed(record.Session, listed) >= dispatchAbsentLooks
		}
		if !ended {
			if isLost(record, listed) {
				d.lost.Store(record.Session, record)
			}
			kept = append(kept, record)
			continue
		}
		_, _ = d.local.EndDispatchSession(ctx, record.Session, d.observed(record.Session))
		delete(d.watched, record.Session)
		delete(d.absent, record.Session)
		d.lost.Delete(record.Session)
	}
	return kept
}

// missed counts a look that did not show the unconfirmed session of a run.
// Only an answer counts: the sessions of a server, or that there is none.
func (d *dispatchSessions) missed(session string, listed error) int {
	if listed == nil || errors.Is(listed, sessionhost.ErrNoServer) {
		d.absent[session]++
	}
	return d.absent[session]
}

// sweep ends the sessions of starts that failed without tmux saying that
// it created nothing. It needs an answer: the server's sessions, or that
// there is no server. A session under the name of an uncertain start is
// that start's when it has its labels and directory and no record.
func (d *dispatchSessions) sweep(ctx context.Context, open []tracking.DispatchSession, live []sessionhost.Session, listed error) {
	if listed != nil && !errors.Is(listed, sessionhost.ErrNoServer) {
		return
	}
	var kept []uncertainStart
	for _, start := range d.uncertain {
		at := slices.IndexFunc(live, func(s sessionhost.Session) bool { return s.ID == start.ID })
		switch {
		case at < 0:
			if start.absent++; start.absent < dispatchAbsentLooks {
				kept = append(kept, start)
			}
		case live[at].Labels != start.Labels || live[at].Dir != start.Dir ||
			slices.ContainsFunc(open, func(record tracking.DispatchSession) bool { return record.Session == start.ID }):
			// The name went to another session: this start created none.
		default:
			if err := d.kill(ctx, start.ID); err != nil && !errors.Is(err, sessionhost.ErrNotFound) {
				kept = append(kept, start)
			}
		}
	}
	d.uncertain = kept
}

// loopDispatchSessions reconciles at once, which settles the records a
// previous daemon left open, and then on every interval.
func loopDispatchSessions(ctx context.Context, d *dispatchSessions, interval time.Duration) {
	tick := time.NewTicker(interval)
	defer tick.Stop()
	for {
		d.reconcile(ctx)
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}
