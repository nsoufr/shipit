package daemon

import (
	"context"
	"errors"
	"os"
	"os/exec"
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

	// MaxDispatchPrompt bounds the initial prompt of a dispatch, a single
	// argument, in bytes below Linux's 128 KiB limit on one argument.
	MaxDispatchPrompt = 96 << 10
	// maxCustomDispatchPrompt bounds a prompt without a skill: the task
	// line and what a person typed.
	maxCustomDispatchPrompt = 16 << 10

	// dispatchBudget bounds one request on both sides: the daemon asks
	// Git, probes the harness and runs tmux.
	dispatchBudget = 30 * time.Second
	// dispatchWatchInterval is how often the daemon looks at tmux while
	// dispatch records are open.
	dispatchWatchInterval = 2 * time.Second

	codeDispatchDirectory errorCode = "dispatch_directory"
	codeDispatchHarness   errorCode = "dispatch_harness"
	codeDispatchLaunch    errorCode = "dispatch_launch"
	codeDispatchHost      errorCode = "dispatch_host"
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
)

func isDispatchMethod(method string) bool {
	return method == dispatchStart || method == dispatchEnd || method == dispatchList
}

// DispatchRequest asks the daemon to start the session of a dispatch or of
// a conversation resume. It names what to start; the daemon derives the
// command, its environment and the launch settings itself.
type DispatchRequest struct {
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

func (p DispatchRequest) valid() bool {
	if !(taskScope{projectScope{p.ProjectID}, p.TaskID}).valid() || !harness.IsNativeAdapter(p.Harness) ||
		!flow.ValidName(string(p.Phase)) || !tracking.ValidDispatchDir(p.Dir) {
		return false
	}
	uuid := func(id string) bool { return id != "" && harness.NativeSessionID(id) == id }
	switch p.Kind {
	case tracking.DispatchKindDispatch:
		limit := MaxDispatchPrompt
		if p.Skill == "" {
			limit = maxCustomDispatchPrompt
		}
		return p.Prompt != "" && len(p.Prompt) <= limit && utf8.ValidString(p.Prompt) && !strings.ContainsRune(p.Prompt, 0) &&
			!strings.HasPrefix(p.Prompt, "-") && uuid(p.DispatchToken) && p.Conversation == "" &&
			(p.Skill == "" || tracking.ValidDispatchSkill(p.Skill))
	case tracking.DispatchKindResume:
		return uuid(p.Conversation) && p.Prompt == "" && p.Skill == "" && p.DispatchToken == ""
	}
	return false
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
// on Shipit's tmux server. When the reply is lost the session may exist.
func (c Client) StartDispatchSession(ctx context.Context, p DispatchRequest) (tracking.DispatchSession, error) {
	if !p.valid() {
		return tracking.DispatchSession{}, tracking.ErrInvalid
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

// dispatchSessions starts, records and ends the dispatch sessions on
// Shipit's tmux server. One lock orders every start, end and look at tmux,
// so a record is never closed for a session that is being started.
type dispatchSessions struct {
	local      *tracking.Local
	configFile string
	host       sessionhost.Host
	mu         sync.Mutex
	// watched are the sessions this daemon process has seen running: it
	// started them or found them live. Only their end is observed.
	watched map[string]bool
}

// newDispatchSessions owns dispatch sessions on the tmux server in the
// runtime directory, launched by this executable's session-exec.
func newDispatchSessions(local *tracking.Local, cfg Config) *dispatchSessions {
	self, _ := os.Executable()
	return &dispatchSessions{local: local, configFile: cfg.ConfigFile, watched: map[string]bool{},
		host: sessionhost.NewTmux(cfg.RuntimeDir, []string{self, "session-exec"})}
}

func (d *dispatchSessions) serve(ctx context.Context, r request) (any, errorCode) {
	ctx, cancel := context.WithTimeout(ctx, dispatchBudget-ioTimeout)
	defer cancel()
	switch r.Method {
	case dispatchStart:
		return track(ctx, r.Params, func(p DispatchRequest) (tracking.DispatchSession, error) { return d.start(ctx, p) })
	case dispatchEnd:
		return track(ctx, r.Params, func(p dispatchEndParams) (DispatchEnded, error) { return d.end(ctx, p.Session) })
	}
	return track(ctx, r.Params, func(p taskScope) (tracking.DispatchSessionList, error) {
		return d.local.DispatchSessions(p.ProjectID, p.TaskID)
	})
}

// dispatchHarnessName is the harness name shown to people.
func dispatchHarnessName(adapter string) string {
	if adapter == "codex" {
		return "Codex"
	}
	return "Claude"
}

// dispatchSessionEnv are the only SHIPIT_ variables a session inherits:
// the directory overrides that a shipit command run inside the session
// needs to reach this daemon and the same harness stores.
var dispatchSessionEnv = []string{"SHIPIT_CONFIG_DIR", "SHIPIT_DATA_DIR", "SHIPIT_RUNTIME_DIR", "SHIPIT_CLAUDE_CONFIG_DIR", "SHIPIT_CODEX_HOME"}

// dispatchEnvironment is a session's environment: the given one, which is
// this process's with what the harness command adds, with the session's
// own directory as PWD and without any SHIPIT_ variable but the directory
// overrides. Like a phase script, a session therefore gets no run-scoped
// flow credential, no released-build token (SHIPIT_BUILD_TOKEN_*) and no
// other variable the daemon reads for itself.
func dispatchEnvironment(env []string, dir string) []string {
	kept := slices.DeleteFunc(slices.Clone(env), func(entry string) bool {
		key, _, _ := strings.Cut(entry, "=")
		return key == "PWD" || key == "OLDPWD" || strings.HasPrefix(key, "SHIPIT_") && !slices.Contains(dispatchSessionEnv, key)
	})
	return append(kept, "PWD="+dir)
}

// start checks a request against the daemon's own state, starts the
// session and records it.
func (d *dispatchSessions) start(ctx context.Context, p DispatchRequest) (tracking.DispatchSession, error) {
	if !p.valid() {
		return tracking.DispatchSession{}, tracking.ErrInvalid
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
	// An unreadable configuration leaves the harness's own defaults, as it
	// does in the overview.
	settings, _ := config.Load(d.configFile)
	adapter := config.ClaudeCode
	if p.Harness == "codex" {
		adapter = config.Codex
	}
	profile := settings.Launch(p.ProjectID, adapter, string(p.Phase))
	if profile.MissingDir() != "" {
		return tracking.DispatchSession{}, ErrDispatchLaunch
	}
	launch := harness.LaunchOptions{Model: profile.Model, Effort: profile.Effort, Permission: profile.Permission,
		Sandbox: profile.Sandbox, Approval: profile.Approval, AddDirs: profile.AddDirs}
	agentsKeyOff := p.Harness == "codex" && harness.CodexAgentsKeyOffSupported(ctx)
	conversation, kind := p.Conversation, "resume"
	var cmd *exec.Cmd
	if resume {
		cmd, err = harness.ResumeCommand(p.Harness, p.Dir, p.Conversation, agentsKeyOff, launch)
	} else {
		// A Claude that takes --session-id starts the conversation under
		// an ID Shipit chose, so the session maps to its transcript.
		if p.Harness == "claude" && harness.ClaudeSessionIDSupported(ctx) {
			conversation = harness.NewSessionID()
		}
		if kind = p.Skill; kind == "" {
			kind = "custom"
		}
		cmd, err = harness.DispatchCommand(p.Harness, p.Dir, p.Prompt, conversation, agentsKeyOff, launch)
	}
	if err != nil {
		return tracking.DispatchSession{}, errors.Join(ErrDispatchHarness, err)
	}
	spec := sessionhost.Spec{Dir: p.Dir, Argv: cmd.Args, Env: dispatchEnvironment(cmd.Env, p.Dir),
		Labels: sessionhost.Labels{Project: string(p.ProjectID), Task: string(p.TaskID), Harness: p.Harness, Kind: kind,
			Phase: string(p.Phase), Conversation: conversation, DispatchToken: p.DispatchToken},
		Title: "task " + string(p.TaskID)[:8] + " · " + dispatchHarnessName(p.Harness)}

	d.mu.Lock()
	defer d.mu.Unlock()
	if d.host.Available() != nil {
		return tracking.DispatchSession{}, ErrDispatchHost
	}
	// tmux gives the new session the name of one that ended, so the ends
	// this daemon can observe are recorded before the name is reused.
	d.settle(ctx)
	started, err := d.host.Start(ctx, spec)
	if err != nil {
		return tracking.DispatchSession{}, errors.Join(ErrDispatchHost, err)
	}
	record, err := d.local.RecordDispatchSession(ctx, tracking.DispatchSession{Session: started.ID, ProjectID: p.ProjectID, TaskID: p.TaskID,
		Harness: p.Harness, Kind: p.Kind, Phase: p.Phase, Skill: p.Skill, Conversation: conversation, DispatchToken: p.DispatchToken, Dir: p.Dir})
	if err != nil {
		// A session without its record does not keep running.
		_ = d.host.Kill(context.WithoutCancel(ctx), started.ID)
		return tracking.DispatchSession{}, err
	}
	d.watched[started.ID] = true
	return record, nil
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
func (d *dispatchSessions) end(ctx context.Context, session string) (DispatchEnded, error) {
	if !tracking.ValidDispatchSessionName(session) {
		return DispatchEnded{}, tracking.ErrInvalid
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	how := tracking.DispatchEndOverview
	err := d.host.Kill(ctx, session)
	gone := errors.Is(err, sessionhost.ErrNotFound)
	if gone {
		how = d.observed(session)
	} else if err != nil {
		return DispatchEnded{}, errors.Join(ErrDispatchHost, err)
	}
	delete(d.watched, session)
	record, err := d.local.EndDispatchSession(ctx, session, how)
	switch {
	case err != nil && !errors.Is(err, tracking.ErrNotFound):
		return DispatchEnded{}, err
	case gone:
		return DispatchEnded{}, tracking.ErrNotFound
	case err != nil:
		return DispatchEnded{Session: session}, nil
	}
	return DispatchEnded{Session: session, Record: &record}, nil
}

// reconcile closes the open records whose sessions tmux no longer lists.
func (d *dispatchSessions) reconcile(ctx context.Context) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.settle(ctx)
}

// settle is reconcile for a caller that holds the lock. It asks tmux only
// while records are open, and concludes nothing from a store or a tmux it
// cannot read.
func (d *dispatchSessions) settle(ctx context.Context) {
	open, err := d.local.OpenDispatchSessions()
	if err != nil || len(open) == 0 {
		return
	}
	live, err := d.host.List(ctx)
	if err != nil {
		return
	}
	for _, record := range open {
		if slices.ContainsFunc(live, func(s sessionhost.Session) bool { return s.ID == record.Session }) {
			d.watched[record.Session] = true
			continue
		}
		_, _ = d.local.EndDispatchSession(ctx, record.Session, d.observed(record.Session))
		delete(d.watched, record.Session)
	}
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
