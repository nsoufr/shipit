package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/sessionhost"
	"github.com/contribyard/shipit/internal/store"
	"github.com/contribyard/shipit/internal/tracking"
)

const (
	dispatchToken        = "11111111-1111-4111-8111-111111111111"
	dispatchConversation = "22222222-2222-4222-8222-222222222222"
	// dispatchProbe answers the capability probes as a harness that offers
	// neither --session-id nor a release Shipit verified, and refuses the
	// Codex keymap override while $0.refuses-keys exists. It never runs a
	// session and never calls a model.
	dispatchProbe = `#!/bin/sh
case "$1" in
--version|--help) exit 0;;
-c) [ -e "$0.refuses-keys" ] && exit 1; exit 0;;
esac
exit 9
`
	// dispatchClaude is a fake Claude Code 2.1.341 that offers --session-id.
	dispatchClaude = `#!/bin/sh
case "$1" in
--version) echo '2.1.341 (Claude Code)'; exit 0;;
--help) printf '%s\n' 'Usage: claude [options] [prompt]' '  --session-id <uuid>  Use a specific session ID' '  -r, --resume [value]  Resume'; exit 0;;
esac
exit 9
`
)

// dispatchHost stands for Shipit's tmux server: it keeps the sessions it is
// asked to start until they are ended or exit.
type dispatchHost struct {
	mu                         sync.Mutex
	ready, starts, lists, ends error
	name                       string
	live                       []sessionhost.Session
	specs                      []sessionhost.Spec
	killed                     []string
	listed, next               int
	// server is the process ID of the server the sessions run on.
	server int
	// hung is a tmux that does not answer: every question waits for its
	// context to end.
	hung bool
	// uncertain is how a start fails after the session was asked for;
	// phantom says that the session was not created after all, and lost
	// is how the listings fail from then on.
	uncertain, lost error
	phantom         bool
	// entered and hold, when set, say that Start began and keep it from
	// returning.
	entered, hold chan struct{}
	// onReady and onList run when the host is asked whether it is usable
	// and for its sessions.
	onReady, onList func()
}

func (h *dispatchHost) Available() error {
	if h.onReady != nil {
		h.onReady()
	}
	return h.ready
}

// wait is a hung tmux: it answers when ctx ends.
func (h *dispatchHost) wait(ctx context.Context) error {
	h.mu.Lock()
	hung := h.hung
	h.mu.Unlock()
	if !hung {
		return nil
	}
	<-ctx.Done()
	return ctx.Err()
}

func (h *dispatchHost) hang(hung bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.hung = hung
}

func (h *dispatchHost) Start(ctx context.Context, spec sessionhost.Spec) (sessionhost.Session, error) {
	if err := h.wait(ctx); err != nil {
		return sessionhost.Session{}, err
	}
	if h.entered != nil {
		close(h.entered)
		<-h.hold
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.starts != nil {
		return sessionhost.Session{}, h.starts
	}
	h.next++
	id := fmt.Sprintf("shipit-%s-%s-%d", spec.Labels.Task[:8], spec.Labels.Harness, h.next)
	if spec.Name != "" {
		id = spec.Name
		if slices.ContainsFunc(h.live, func(s sessionhost.Session) bool { return s.ID == id }) {
			return sessionhost.Session{}, errors.New("duplicate session")
		}
	}
	if h.name != "" {
		id = h.name
	}
	session := sessionhost.Session{ID: id, Labels: spec.Labels, Dir: spec.Dir, Server: h.server}
	h.specs = append(h.specs, spec)
	if !h.phantom {
		h.live = append(h.live, session)
	}
	if h.uncertain != nil {
		h.lists = h.lost
		return sessionhost.Session{ID: id, Labels: spec.Labels, Dir: spec.Dir}, errors.Join(sessionhost.ErrUncertain, h.uncertain)
	}
	return session, nil
}

func (h *dispatchHost) Sessions(ctx context.Context) ([]sessionhost.Session, error) {
	if err := h.wait(ctx); err != nil {
		return nil, err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.listed++
	if h.onList != nil {
		h.onList()
	}
	if h.lists != nil {
		return nil, h.lists
	}
	return slices.Clone(h.live), nil
}

func (h *dispatchHost) Kill(ctx context.Context, id string) error {
	if err := h.wait(ctx); err != nil {
		return err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.ends != nil {
		return h.ends
	}
	h.killed = append(h.killed, id)
	return h.remove(id)
}

func (h *dispatchHost) remove(id string) error {
	before := len(h.live)
	h.live = slices.DeleteFunc(h.live, func(s sessionhost.Session) bool { return s.ID == id })
	if len(h.live) == before {
		return sessionhost.ErrNotFound
	}
	return nil
}

// exit is a harness that exited: its session is gone without anyone
// asking the daemon.
func (h *dispatchHost) exit(t *testing.T, id string) {
	t.Helper()
	h.mu.Lock()
	defer h.mu.Unlock()
	resourceOK(t, h.remove(id))
}

func (h *dispatchHost) spec(t *testing.T) sessionhost.Spec {
	t.Helper()
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.specs) == 0 {
		t.Fatal("no session was started")
	}
	return h.specs[len(h.specs)-1]
}

func (h *dispatchHost) count() (specs, lists int, killed []string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.specs), h.listed, slices.Clone(h.killed)
}

type dispatchFixture struct {
	*resourceFixture
	host     *dispatchHost
	sessions *dispatchSessions
	local    *tracking.Local
	task     tracking.Task
	bin      string
	client   Client
	// dispatched counts the dispatches the fixture made up.
	dispatched int
}

// stepClock advances one second on every reading.
type stepClock struct {
	mu sync.Mutex
	at time.Time
}

func (c *stepClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.at = c.at.Add(time.Second)
	return c.at
}

// newDispatchFixture has a project with a real repository, a task, fake
// harnesses and Git as the daemon's whole PATH, and a dispatch owner on a
// fake host. serve says whether requests go over a real socket.
func newDispatchFixture(t *testing.T, serve bool) *dispatchFixture {
	t.Helper()
	f := &dispatchFixture{resourceFixture: newResourceFixture(t), host: &dispatchHost{}}
	f.bin = t.TempDir()
	git, err := exec.LookPath("git")
	resourceOK(t, err)
	resourceOK(t, os.Symlink(git, filepath.Join(f.bin, "git")))
	for _, name := range []string{"claude", "codex"} {
		resourceOK(t, os.WriteFile(filepath.Join(f.bin, name), []byte(dispatchProbe), 0700))
	}
	t.Setenv("PATH", f.bin)
	f.local = tracking.NewLocal(f.db, (&stepClock{at: time.Date(2026, 12, 23, 9, 0, 0, 0, time.UTC)}).now)
	f.task, err = f.local.CreateTask(f.owner, tracking.NewTask{Title: "Dispatch fixture"})
	resourceOK(t, err)
	f.sessions = ownDispatchSessions(f.local, f.host)
	f.sessions.verify = f.resources.verifyContinuationWorkspace
	f.resources.dispatch = f.sessions
	if serve {
		f.client = serveFixture(t, f.resourceFixture, Config{})
	}
	return f
}

// dispatch is a dispatch a person reviewed. Each has its own token, as the
// overview gives every dispatch one; the first has dispatchToken.
func (f *dispatchFixture) dispatch() DispatchRequest {
	token := dispatchToken
	if f.dispatched++; f.dispatched > 1 {
		token = fmt.Sprintf("11111111-1111-4111-8111-%012d", f.dispatched)
	}
	return DispatchRequest{ProjectID: f.owner, TaskID: f.task.ID, Harness: "claude", Kind: tracking.DispatchKindDispatch,
		Phase: f.task.Phase, Skill: "shipit-investigate", Prompt: "/shipit-investigate Shipit task", Dir: f.repo, DispatchToken: token}
}

func (f *dispatchFixture) resume() DispatchRequest {
	return DispatchRequest{ProjectID: f.owner, TaskID: f.task.ID, Harness: "codex", Kind: tracking.DispatchKindResume,
		Phase: f.task.Phase, Conversation: dispatchConversation, Dir: f.repo}
}

func (f *dispatchFixture) open(t *testing.T) []tracking.DispatchSession {
	t.Helper()
	open, err := f.local.OpenDispatchSessions()
	resourceOK(t, err)
	return open
}

func (f *dispatchFixture) records(t *testing.T) []tracking.DispatchSession {
	t.Helper()
	listed, err := f.local.DispatchSessions(f.owner, f.task.ID)
	resourceOK(t, err)
	return listed.Sessions
}

func TestTask76DaemonStartsADispatchSession(t *testing.T) {
	t.Setenv("TASK76_SHELL", "the shell that started the daemon")
	t.Setenv("PWD", "/where/the/daemon/started")
	t.Setenv("OLDPWD", "/before")
	f := newDispatchFixture(t, true)
	ctx := t.Context()

	record, err := f.client.StartDispatchSession(ctx, f.dispatch())
	resourceOK(t, err)
	name := "shipit-" + string(f.task.ID)[:8] + "-claude-1"
	want := tracking.DispatchSession{ID: record.ID, Session: name, ProjectID: f.owner, TaskID: f.task.ID, Harness: "claude",
		Kind: tracking.DispatchKindDispatch, Phase: f.task.Phase, Skill: "shipit-investigate", DispatchToken: dispatchToken,
		Dir: f.repo, StartedAt: record.StartedAt}
	if record != want || !record.Valid() {
		t.Fatalf("record %+v, want %+v", record, want)
	}
	// The session is the one the overview used to start: the harness in the
	// requested directory with the prompt as its only operand, the same
	// labels and status line, and no run status directory.
	spec := f.host.spec(t)
	labels := sessionhost.Labels{Project: string(f.owner), Task: string(f.task.ID), Harness: "claude", Kind: "shipit-investigate",
		Phase: string(f.task.Phase), DispatchToken: dispatchToken}
	if spec.Dir != f.repo || !slices.Equal(spec.Argv, []string{filepath.Join(f.bin, "claude"), "/shipit-investigate Shipit task"}) ||
		spec.Labels != labels || spec.Title != "task "+string(f.task.ID)[:8]+" · Claude" || spec.StatusDir != "" {
		t.Fatalf("spec %+v", spec)
	}
	// It runs with the daemon's environment, in its own directory.
	env := map[string]int{}
	for _, entry := range spec.Env {
		env[entry]++
	}
	for _, entry := range []string{"TASK76_SHELL=the shell that started the daemon", "PATH=" + f.bin, "PWD=" + f.repo, "CLAUDE_CODE_DISABLE_AGENT_VIEW=1"} {
		if env[entry] != 1 {
			t.Errorf("environment has %d of %q", env[entry], entry)
		}
	}
	for _, entry := range spec.Env {
		if key, _, _ := strings.Cut(entry, "="); key == "OLDPWD" || key == FlowLeaseEnv || key == "PWD" && entry != "PWD="+f.repo {
			t.Errorf("environment holds %q", entry)
		}
	}

	// A custom prompt in Codex: no skill, the keymap override, no
	// conversation known up front.
	custom := f.dispatch()
	custom.Harness, custom.Skill, custom.Prompt = "codex", "", "Shipit task\n\nWhy does it fail?"
	second, err := f.client.StartDispatchSession(ctx, custom)
	resourceOK(t, err)
	spec = f.host.spec(t)
	if second.Skill != "" || second.Conversation != "" || second.Session != "shipit-"+string(f.task.ID)[:8]+"-codex-2" || spec.Labels.Kind != "custom" ||
		!slices.Equal(spec.Argv, []string{filepath.Join(f.bin, "codex"), "-c", "tui.keymap.global.open_agents=[]", custom.Prompt}) ||
		spec.Title != "task "+string(f.task.ID)[:8]+" · Codex" {
		t.Fatalf("custom record %+v spec %+v", second, spec)
	}
	// A Codex that refuses the override starts without it.
	resourceOK(t, os.WriteFile(filepath.Join(f.bin, "codex.refuses-keys"), nil, 0600))
	custom.DispatchToken = f.dispatch().DispatchToken
	_, err = f.client.StartDispatchSession(ctx, custom)
	resourceOK(t, err)
	if spec = f.host.spec(t); !slices.Equal(spec.Argv, []string{filepath.Join(f.bin, "codex"), custom.Prompt}) {
		t.Fatalf("codex without the override: %q", spec.Argv)
	}
	// A Claude that takes --session-id gets a conversation ID the daemon
	// chose, and the record and the label carry it.
	resourceOK(t, os.WriteFile(filepath.Join(f.bin, "claude"), []byte(dispatchClaude), 0700))
	named, err := f.client.StartDispatchSession(ctx, f.dispatch())
	resourceOK(t, err)
	spec = f.host.spec(t)
	if named.Conversation == "" || spec.Labels.Conversation != named.Conversation ||
		!slices.Equal(spec.Argv, []string{filepath.Join(f.bin, "claude"), "--session-id", named.Conversation, "/shipit-investigate Shipit task"}) {
		t.Fatalf("named record %+v spec %+v", named, spec)
	}

	listed, err := f.client.DispatchSessions(ctx, f.owner, f.task.ID)
	resourceOK(t, err)
	if listed.More || len(listed.Sessions) != 4 || listed.Sessions[0] != named || listed.Sessions[3] != record {
		t.Fatalf("listed %+v", listed)
	}
	// A dispatch is no daemon run, and it changes nothing else.
	process := f.resources.describeProcess(Config{})
	if process.ActiveRuns != 0 || process.ManagedSessions != 0 || process.Runs != nil {
		t.Fatalf("a dispatch counted as a run: %+v", process)
	}
	task, err := f.local.GetTask(f.owner, f.task.ID)
	resourceOK(t, err)
	if fmt.Sprintf("%+v", task) != fmt.Sprintf("%+v", f.task) {
		t.Fatalf("dispatch changed the task: %+v", task)
	}
	status, err := f.local.GetTaskRuns(f.owner, f.task.ID)
	resourceOK(t, err)
	if len(status.Candidates) != 0 {
		t.Fatalf("dispatch recorded a daemon run: %+v", status)
	}
}

func TestTask76DaemonEnvironmentNeverCarriesARunCredential(t *testing.T) {
	// The request goes straight to the owner: a client in this process
	// would send the credential and be denied.
	t.Setenv(FlowLeaseEnv, "run-credential")
	f := newDispatchFixture(t, false)
	_, err := f.sessions.start(t.Context(), f.dispatch())
	resourceOK(t, err)
	for _, entry := range f.host.spec(t).Env {
		if strings.HasPrefix(entry, FlowLeaseEnv+"=") {
			t.Fatalf("session environment holds %q", entry)
		}
	}
	got := dispatchEnvironment([]string{"A=1", FlowLeaseEnv + "=secret", "PWD=/old", "OLDPWD=/older", "PWDX=kept"}, "/work")
	if want := []string{"A=1", "PWDX=kept", "PWD=/work"}; !slices.Equal(got, want) {
		t.Fatalf("environment %q, want %q", got, want)
	}
}

// The daemon reads secrets and its own settings from SHIPIT_ variables: a
// released-build token, test and fixture switches. A session gets none of
// them. It keeps the five directory overrides, which a shipit command run
// inside the session needs to reach the same daemon and stores, as it did
// when the overview started the session.
func TestTask76DaemonEnvironmentKeepsDaemonOnlyVariablesToItself(t *testing.T) {
	t.Setenv("SHIPIT_BUILD_TOKEN_FIXTURE", "build-secret")
	t.Setenv("SHIPIT_TODOIST_OAUTH_FIXTURE", "fixture")
	t.Setenv("SHIPIT_RUNTIME_DIR", "/run/shipit")
	t.Setenv("TASK76_SHELL", "kept")
	f := newDispatchFixture(t, false)
	_, err := f.sessions.start(t.Context(), f.dispatch())
	resourceOK(t, err)
	env := f.host.spec(t).Env
	for _, entry := range env {
		if strings.HasPrefix(entry, "SHIPIT_") && entry != "SHIPIT_RUNTIME_DIR=/run/shipit" {
			t.Fatalf("session environment holds %q", entry)
		}
	}
	if !slices.Contains(env, "SHIPIT_RUNTIME_DIR=/run/shipit") || !slices.Contains(env, "TASK76_SHELL=kept") {
		t.Fatalf("session environment lost the shell's variables: %q", env)
	}
	got := dispatchEnvironment([]string{"SHIPIT_BUILD_TOKEN_FIXTURE=secret", "SHIPIT_CONFIG_DIR=/c", "SHIPIT_DATA_DIR=/d", "SHIPIT_RUNTIME_DIR=/r",
		"SHIPIT_CLAUDE_CONFIG_DIR=/cc", "SHIPIT_CODEX_HOME=/ch", "SHIPIT_BIN=/b", "SHIPIT_PROJECT_ID=p", "SHIPIT_TASK_ID=t", "SHIPIT_PHASE=build",
		"SHIPIT_FLOW_DIR=/f", "SHIPIT_COVERAGE_DIR=/cov", "SHIPIT_RUNTIME_DIRX=x", "SHIPIT_=empty", "SHIPITX=kept", "shipit_lower=kept", "HOME=/h"}, "/work")
	if want := []string{"SHIPIT_CONFIG_DIR=/c", "SHIPIT_DATA_DIR=/d", "SHIPIT_RUNTIME_DIR=/r", "SHIPIT_CLAUDE_CONFIG_DIR=/cc", "SHIPIT_CODEX_HOME=/ch",
		"SHIPITX=kept", "shipit_lower=kept", "HOME=/h", "PWD=/work"}; !slices.Equal(got, want) {
		t.Fatalf("environment %q, want %q", got, want)
	}
}

func TestTask76DaemonResumesAConversation(t *testing.T) {
	f := newDispatchFixture(t, true)
	ctx := t.Context()
	record, err := f.client.StartDispatchSession(ctx, f.resume())
	resourceOK(t, err)
	spec := f.host.spec(t)
	if record.Kind != tracking.DispatchKindResume || record.Conversation != dispatchConversation || record.Skill != "" || record.DispatchToken != "" ||
		spec.Labels.Kind != "resume" || spec.Labels.Conversation != dispatchConversation || spec.Dir != f.repo ||
		!slices.Equal(spec.Argv, []string{filepath.Join(f.bin, "codex"), "resume", "-c", "tui.keymap.global.open_agents=[]", dispatchConversation}) {
		t.Fatalf("resume record %+v spec %+v", record, spec)
	}
	claude := f.resume()
	claude.Harness = "claude"
	_, err = f.client.StartDispatchSession(ctx, claude)
	resourceOK(t, err)
	if spec = f.host.spec(t); !slices.Equal(spec.Argv, []string{filepath.Join(f.bin, "claude"), "--resume", dispatchConversation}) {
		t.Fatalf("claude resumed with %q", spec.Argv)
	}
	// The reviewed phase must still be the task's.
	stale := f.resume()
	stale.Phase = tracking.PhaseBuild
	_, err = f.client.StartDispatchSession(ctx, stale)
	resourceError(t, err, tracking.ErrConflict)
	// A dispatch keeps the phase it was reviewed in.
	moved := f.dispatch()
	moved.Phase = tracking.PhaseBuild
	record, err = f.client.StartDispatchSession(ctx, moved)
	resourceOK(t, err)
	if record.Phase != tracking.PhaseBuild || f.host.spec(t).Labels.Phase != string(tracking.PhaseBuild) {
		t.Fatalf("dispatch phase: %+v", record)
	}
	if specs, _, _ := f.host.count(); specs != 3 {
		t.Fatalf("sessions started: %d", specs)
	}
}

func TestTask76DaemonRefusesWhatItCannotVerify(t *testing.T) {
	f := newDispatchFixture(t, true)
	ctx := t.Context()
	// Another repository, a directory below the worktree and a directory
	// that is no repository are not directories of this project's dispatch.
	foreign := filepath.Join(filepath.Dir(f.repo), "foreign")
	resourceOK(t, os.Mkdir(foreign, 0700))
	fixtureGit(t, foreign, "init", "--initial-branch=fixture")
	below := filepath.Join(f.repo, "below")
	resourceOK(t, os.Mkdir(below, 0700))
	for name, dir := range map[string]string{"another repository": foreign, "below the worktree": below, "no repository": t.TempDir(), "missing": filepath.Join(f.repo, "gone")} {
		for _, request := range []DispatchRequest{f.dispatch(), f.resume()} {
			request.Dir = dir
			if _, err := f.client.StartDispatchSession(ctx, request); !errors.Is(err, ErrDispatchDirectory) {
				t.Errorf("%s (%s): %v", name, request.Kind, err)
			}
		}
	}
	// A linked worktree of the project is one.
	linked := filepath.Join(filepath.Dir(f.repo), "linked")
	fixtureGit(t, f.repo, "worktree", "add", "--detach", "-q", linked)
	request := f.dispatch()
	request.Dir = linked
	_, err := f.client.StartDispatchSession(ctx, request)
	resourceOK(t, err)

	request = f.dispatch()
	request.TaskID = tracking.TaskID(strings.Repeat("f", 32))
	_, err = f.client.StartDispatchSession(ctx, request)
	resourceError(t, err, tracking.ErrNotFound)

	// The harness comes from the daemon's PATH.
	resourceOK(t, os.Rename(filepath.Join(f.bin, "codex"), filepath.Join(f.bin, "codex.off")))
	_, err = f.client.StartDispatchSession(ctx, f.resume())
	resourceError(t, err, ErrDispatchHarness)
	codex := f.dispatch()
	codex.Harness = "codex"
	_, err = f.client.StartDispatchSession(ctx, codex)
	resourceError(t, err, ErrDispatchHarness)
	resourceOK(t, os.Rename(filepath.Join(f.bin, "codex.off"), filepath.Join(f.bin, "codex")))

	// The launch settings are the daemon's own configuration.
	extra := filepath.Join(filepath.Dir(f.repo), "extra")
	resourceOK(t, os.Mkdir(extra, 0700))
	f.sessions.configFile = filepath.Join(filepath.Dir(f.repo), "launch.json")
	resourceOK(t, os.WriteFile(f.sessions.configFile, []byte(`{"version":1,"projects":{"`+string(f.owner)+`":{"roles":{},"launch":{
		"claude-code":{"default":{"model":"opus","permission":"plan","add_dirs":["`+extra+`"]}},
		"codex":{"default":{"add_dirs":["`+extra+`/gone"]}}}}}}`), 0600))
	_, err = f.client.StartDispatchSession(ctx, f.dispatch())
	resourceOK(t, err)
	if spec := f.host.spec(t); !slices.Equal(spec.Argv, []string{filepath.Join(f.bin, "claude"), "--add-dir=" + extra, "--model", "opus",
		"--permission-mode", "plan", "/shipit-investigate Shipit task"}) {
		t.Fatalf("launch settings: %q", spec.Argv)
	}
	_, err = f.client.StartDispatchSession(ctx, f.resume())
	resourceError(t, err, ErrDispatchLaunch)
	f.sessions.configFile = ""

	// A host that cannot run sessions, and one that fails to start one.
	started, _, _ := f.host.count()
	f.host.ready = sessionhost.ErrUnavailable
	_, err = f.client.StartDispatchSession(ctx, f.dispatch())
	resourceError(t, err, ErrDispatchHost)
	f.host.ready, f.host.starts = nil, errors.New("tmux failed")
	_, err = f.client.StartDispatchSession(ctx, f.dispatch())
	resourceError(t, err, ErrDispatchHost)
	f.host.starts = nil
	// A session the daemon cannot record does not keep running.
	f.host.name = "persons-session"
	_, err = f.client.StartDispatchSession(ctx, f.dispatch())
	resourceError(t, err, tracking.ErrInvalid)
	if specs, _, killed := f.host.count(); specs != started+1 || !slices.Equal(killed, []string{"persons-session"}) {
		t.Fatalf("unrecorded session: %d started, killed %q", specs-started, killed)
	}
	f.host.name = ""
	if open := f.open(t); len(open) != 2 {
		t.Fatalf("refused requests left records: %+v", open)
	}
}

func TestTask76RequestsAreValidatedOnBothSides(t *testing.T) {
	f := newDispatchFixture(t, true)
	cfg := Config{RuntimeDir: f.client.RuntimeDir}
	frame := func(method string, params any, extra string) string {
		raw, err := json.Marshal(params)
		resourceOK(t, err)
		return `{"version":1,"method":"` + method + `","params":` + string(raw) + extra + "}\n"
	}
	long := strings.Repeat("p", MaxDispatchPrompt)
	for name, change := range map[string]func(*DispatchRequest){
		"project":                  func(p *DispatchRequest) { p.ProjectID = "p" },
		"task":                     func(p *DispatchRequest) { p.TaskID = "t" },
		"harness":                  func(p *DispatchRequest) { p.Harness = "/bin/sh" },
		"kind":                     func(p *DispatchRequest) { p.Kind = "run" },
		"phase":                    func(p *DispatchRequest) { p.Phase = "Not A Phase" },
		"relative directory":       func(p *DispatchRequest) { p.Dir = "repo" },
		"directory with a control": func(p *DispatchRequest) { p.Dir += "\x1b[2K" },
		"long directory":           func(p *DispatchRequest) { p.Dir = "/" + strings.Repeat("d", 4096) },
		"no prompt":                func(p *DispatchRequest) { p.Prompt = "" },
		"prompt read as an option": func(p *DispatchRequest) { p.Prompt = "--dangerously-skip-permissions" },
		"prompt with NUL":          func(p *DispatchRequest) { p.Prompt = "a\x00b" },
		"prompt that is not UTF-8": func(p *DispatchRequest) { p.Prompt = "a\xffb" },
		"skill read as an option":  func(p *DispatchRequest) { p.Skill = "-c" },
		"no token":                 func(p *DispatchRequest) { p.DispatchToken = "" },
		"token":                    func(p *DispatchRequest) { p.DispatchToken = "latest" },
		"dispatch of a conversation": func(p *DispatchRequest) {
			p.Conversation = dispatchConversation
		},
		"resume without a conversation": func(p *DispatchRequest) { *p = f.resume(); p.Conversation = "" },
		"resume of a name":              func(p *DispatchRequest) { *p = f.resume(); p.Conversation = "latest" },
		"resume with a prompt":          func(p *DispatchRequest) { *p = f.resume(); p.Prompt = "continue" },
		"resume with a skill":           func(p *DispatchRequest) { *p = f.resume(); p.Skill = "shipit-qa" },
		"resume with a token":           func(p *DispatchRequest) { *p = f.resume(); p.DispatchToken = dispatchToken },
	} {
		request := f.dispatch()
		change(&request)
		if _, err := f.client.StartDispatchSession(t.Context(), request); err != tracking.ErrInvalid {
			t.Errorf("client sent %s: %v", name, err)
		}
		// A JSON frame cannot carry text that is not UTF-8.
		if name == "prompt that is not UTF-8" {
			continue
		}
		if reply := string(rawTracking(t, cfg, frame(dispatchStart, request, ""))); reply != `{"version":1,"error":"invalid_input"}`+"\n" {
			t.Errorf("daemon answered %s with %s", name, reply)
		}
	}
	if specs, _, _ := f.host.count(); specs != 0 {
		t.Fatalf("an invalid request started %d sessions", specs)
	}
	// The longest prompt travels in one request frame, far over the short
	// frame, and one byte more does not.
	inline := f.dispatch()
	inline.Prompt = long
	record, err := f.client.StartDispatchSession(t.Context(), inline)
	resourceOK(t, err)
	if spec := f.host.spec(t); record.Session == "" || spec.Argv[len(spec.Argv)-1] != long {
		t.Fatalf("long prompt was not passed whole: %d bytes", len(spec.Argv[len(spec.Argv)-1]))
	}
	// A custom prompt has the same bound: its task line holds the task's
	// title, which a person chose.
	custom := f.dispatch()
	custom.Skill, custom.Prompt = "", long
	_, err = f.client.StartDispatchSession(t.Context(), custom)
	resourceOK(t, err)
	// A prompt over the bound is refused for that reason, on both sides,
	// and not as a request that is not one.
	for _, skill := range []string{"shipit-investigate", ""} {
		over := f.dispatch()
		over.Skill, over.Prompt = skill, long+"p"
		_, err = f.client.StartDispatchSession(t.Context(), over)
		resourceError(t, err, ErrDispatchPrompt)
		if errors.Is(err, tracking.ErrInvalid) {
			t.Fatalf("a long prompt was refused as invalid: %v", err)
		}
		if reply := string(rawTracking(t, cfg, frame(dispatchStart, over, ""))); reply != `{"version":1,"error":"dispatch_prompt"}`+"\n" {
			t.Fatalf("the daemon answered a long prompt with %s", reply)
		}
	}
	if specs, _, _ := f.host.count(); specs != 2 {
		t.Fatalf("a prompt over the bound started a session: %d", specs)
	}
	huge := f.dispatch()
	huge.Prompt = strings.Repeat("p", maxTrackingRequest)
	if reply := string(rawTracking(t, cfg, frame(dispatchStart, huge, ""))); reply != `{"version":1,"error":"request_too_large"}`+"\n" {
		t.Fatalf("oversized frame answered %s", reply)
	}
	// Only the start may be long: the other methods keep the short frame.
	padded := `{"version":1,"method":"dispatch.end","params":{"session":"shipit-x","pad":"` + strings.Repeat("p", maxFrame) + `"}}` + "\n"
	if reply := string(rawTracking(t, cfg, padded)); reply != `{"version":1,"error":"invalid_request"}`+"\n" {
		t.Fatalf("long end request answered %s", reply)
	}

	// A run-scoped flow credential is denied every method, even for its
	// own project and task.
	key, revoke := f.resources.flowCredentials.issue(flowGrant{role: flowAgent, owner: f.owner, task: f.task.ID})
	defer revoke()
	credential := `,"credential":"` + key + `"`
	scope := map[string]string{"project_id": string(f.owner), "task_id": string(f.task.ID)}
	for name, request := range map[string]string{
		"start": frame(dispatchStart, f.dispatch(), credential),
		"end":   frame(dispatchEnd, map[string]string{"session": record.Session}, credential),
		"list":  frame(dispatchList, scope, credential),
	} {
		if reply := string(rawTracking(t, cfg, request)); reply != `{"version":1,"error":"flow_credential_denied"}`+"\n" {
			t.Errorf("%s with a run credential answered %s", name, reply)
		}
	}
	t.Setenv(FlowLeaseEnv, key)
	_, err = f.client.StartDispatchSession(t.Context(), f.dispatch())
	resourceError(t, err, ErrFlowCredential)
	_, err = f.client.EndDispatchSession(t.Context(), record.Session)
	resourceError(t, err, ErrFlowCredential)
	_, err = f.client.DispatchSessions(t.Context(), f.owner, f.task.ID)
	resourceError(t, err, ErrFlowCredential)
	resourceOK(t, os.Unsetenv(FlowLeaseEnv))
	if specs, _, killed := f.host.count(); specs != 2 || len(killed) != 0 {
		t.Fatalf("denied requests acted: %d started, killed %q", specs, killed)
	}

	// Members the methods do not have, and the other shapes, are refused.
	for request, want := range map[string]string{
		frame(dispatchStart, map[string]any{"argv": []string{"/bin/sh"}}, ""):                                         "invalid_request",
		frame(dispatchStart, map[string]any{"project_id": nil}, ""):                                                   "invalid_request",
		frame(dispatchEnd, map[string]string{"session": "persons-session"}, ""):                                       "invalid_input",
		frame(dispatchEnd, map[string]string{"session": "shipit-#{pane_pid}"}, ""):                                    "invalid_input",
		frame(dispatchEnd, map[string]string{"session": record.Session, "signal": "9"}, ""):                           "invalid_request",
		frame(dispatchList, map[string]string{"project_id": string(f.owner)}, ""):                                     "invalid_input",
		frame(dispatchList, map[string]string{"project_id": "p", "task_id": "t"}, ""):                                 "invalid_input",
		`{"version":1,"method":"dispatch.list"}` + "\n":                                                               "invalid_request",
		`{"version":1,"method":"dispatch.kill","params":{"session":"shipit-x"}}` + "\n":                               "unknown_method",
		frame(dispatchList, map[string]string{"project_id": string(f.owner), "task_id": strings.Repeat("f", 32)}, ""): "not_found",
	} {
		if reply := string(rawTracking(t, cfg, request)); reply != `{"version":1,"error":"`+want+`"}`+"\n" {
			t.Errorf("%s answered %s, want %s", strings.TrimSpace(request), reply, want)
		}
	}
	_, err = f.client.EndDispatchSession(t.Context(), "persons-session")
	resourceError(t, err, tracking.ErrInvalid)
	_, err = f.client.DispatchSessions(t.Context(), f.owner, "t")
	resourceError(t, err, tracking.ErrInvalid)
}

func TestTask76EndGoesThroughTheDaemon(t *testing.T) {
	f := newDispatchFixture(t, true)
	ctx := t.Context()
	record, err := f.client.StartDispatchSession(ctx, f.dispatch())
	resourceOK(t, err)
	ended, err := f.client.EndDispatchSession(ctx, record.Session)
	resourceOK(t, err)
	if ended.Session != record.Session || ended.Record == nil || ended.Record.End != tracking.DispatchEndOverview ||
		!ended.Record.EndedAt.After(record.StartedAt) || ended.Record.ID != record.ID {
		t.Fatalf("ended %+v", ended)
	}
	if _, _, killed := f.host.count(); !slices.Equal(killed, []string{record.Session}) || len(f.open(t)) != 0 {
		t.Fatalf("killed %q, open %+v", killed, f.open(t))
	}
	// Ending it again finds nothing.
	_, err = f.client.EndDispatchSession(ctx, record.Session)
	resourceError(t, err, tracking.ErrNotFound)

	// A session whose harness exited before the request is closed as the
	// daemon observed it, and the overview learns that it was gone.
	gone, err := f.client.StartDispatchSession(ctx, f.dispatch())
	resourceOK(t, err)
	f.host.exit(t, gone.Session)
	_, err = f.client.EndDispatchSession(ctx, gone.Session)
	resourceError(t, err, tracking.ErrNotFound)
	if records := f.records(t); records[0].ID != gone.ID || records[0].End != tracking.DispatchEndExited {
		t.Fatalf("gone session's record: %+v", records[0])
	}

	// A daemon run's session has no dispatch record and is ended as before.
	run := sessionhost.Session{ID: "shipit-run_0123456789abcdef0123456789abcdef"}
	f.host.live = append(f.host.live, run)
	ended, err = f.client.EndDispatchSession(ctx, run.ID)
	resourceOK(t, err)
	if ended.Session != run.ID || ended.Record != nil {
		t.Fatalf("run session ended as %+v", ended)
	}

	// A session tmux could not end stays open.
	kept, err := f.client.StartDispatchSession(ctx, f.dispatch())
	resourceOK(t, err)
	f.host.ends = errors.New("tmux failed")
	_, err = f.client.EndDispatchSession(ctx, kept.Session)
	resourceError(t, err, ErrDispatchHost)
	if open := f.open(t); len(open) != 1 || open[0].ID != kept.ID {
		t.Fatalf("open after a failed end: %+v", open)
	}
	// A record the store cannot close is reported, after the session ended.
	f.host.ends = nil
	resourceOK(t, f.db.Write([]store.Change{{Namespace: "tracking.dispatch_sessions_open", Key: kept.Session, Value: []byte("{")}},
		[]store.NewEvent{{Namespace: "fixture", Data: []byte("{}")}}))
	_, err = f.client.EndDispatchSession(ctx, kept.Session)
	resourceError(t, err, store.ErrCorrupt)
}

func TestTask76DaemonObservesTheEndOfItsSessions(t *testing.T) {
	f := newDispatchFixture(t, false)
	ctx := t.Context()
	// Nothing is open: the daemon does not ask tmux.
	f.sessions.reconcile(ctx)
	if _, lists, _ := f.host.count(); lists != 0 {
		t.Fatalf("tmux was listed %d times without an open record", lists)
	}
	first, err := f.sessions.start(ctx, f.dispatch())
	resourceOK(t, err)
	second, err := f.sessions.start(ctx, f.resume())
	resourceOK(t, err)
	third, err := f.sessions.start(ctx, f.dispatch())
	resourceOK(t, err)
	f.sessions.reconcile(ctx)
	if open := f.open(t); len(open) != 3 {
		t.Fatalf("live sessions were closed: %+v", open)
	}
	// While tmux cannot be read nothing is concluded.
	f.host.exit(t, first.Session)
	f.host.lists = errors.New("tmux failed")
	f.sessions.reconcile(ctx)
	if open := f.open(t); len(open) != 3 {
		t.Fatalf("a failed listing closed records: %+v", open)
	}
	// A harness that exits while the daemon watches is recorded as exited.
	f.host.lists = nil
	f.sessions.reconcile(ctx)
	records := f.records(t)
	if len(f.open(t)) != 2 || records[2].ID != first.ID || records[2].End != tracking.DispatchEndExited || !records[2].EndedAt.After(first.StartedAt) {
		t.Fatalf("exited session: %+v", records)
	}

	// The daemon stops and another starts. A session that ended meanwhile
	// was not observed; one that is still live stays open, attachable and
	// endable, and its later exit is observed.
	f.host.exit(t, second.Session)
	restarted := ownDispatchSessions(f.local, f.host)
	restarted.reconcile(ctx)
	records = f.records(t)
	if open := f.open(t); len(open) != 1 || open[0].ID != third.ID || records[1].ID != second.ID || records[1].End != tracking.DispatchEndUnobserved {
		t.Fatalf("after the restart: open %+v, records %+v", open, records)
	}
	f.host.exit(t, third.Session)
	restarted.reconcile(ctx)
	if records = f.records(t); len(f.open(t)) != 0 || records[0].End != tracking.DispatchEndExited {
		t.Fatalf("exit after the restart: %+v", records[0])
	}
	// A live session of the previous daemon is ended through the new one.
	fourth, err := f.sessions.start(ctx, f.dispatch())
	resourceOK(t, err)
	successor := ownDispatchSessions(f.local, f.host)
	ended, err := successor.end(ctx, fourth.Session)
	resourceOK(t, err)
	if ended.Record == nil || ended.Record.End != tracking.DispatchEndOverview {
		t.Fatalf("ended through the successor: %+v", ended)
	}
	// One that ended before the successor ever saw it was not observed.
	fifth, err := f.sessions.start(ctx, f.dispatch())
	resourceOK(t, err)
	f.host.exit(t, fifth.Session)
	_, err = ownDispatchSessions(f.local, f.host).end(ctx, fifth.Session)
	resourceError(t, err, tracking.ErrNotFound)
	if records = f.records(t); records[0].ID != fifth.ID || records[0].End != tracking.DispatchEndUnobserved {
		t.Fatalf("unobserved end: %+v", records[0])
	}
	// A store that cannot be read concludes nothing.
	sixth, err := f.sessions.start(ctx, f.dispatch())
	resourceOK(t, err)
	resourceOK(t, f.db.Write([]store.Change{{Namespace: "tracking.dispatch_sessions_open", Key: "shipit-broken", Value: []byte("{")}},
		[]store.NewEvent{{Namespace: "fixture", Data: []byte("{}")}}))
	f.host.exit(t, sixth.Session)
	_, before, _ := f.host.count()
	f.sessions.reconcile(ctx)
	if _, lists, _ := f.host.count(); lists != before {
		t.Fatal("tmux was listed for an unreadable store")
	}
}

func TestTask76DaemonWatchesWhileItServes(t *testing.T) {
	f := newDispatchFixture(t, false)
	record, err := f.sessions.start(t.Context(), f.dispatch())
	resourceOK(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		loopDispatchSessions(ctx, f.sessions, time.Millisecond)
	}()
	f.host.exit(t, record.Session)
	deadline := time.Now().Add(5 * time.Second)
	for len(f.open(t)) != 0 {
		if time.Now().After(deadline) {
			t.Fatal("the watch did not close the record of an exited session")
		}
		time.Sleep(time.Millisecond)
	}
	if records := f.records(t); records[0].End != tracking.DispatchEndExited {
		t.Fatalf("watched end: %+v", records[0])
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the watch did not stop with the daemon")
	}
}

// A served daemon owns dispatch sessions on Shipit's tmux server in its
// runtime directory without being given a host.
func TestTask76ServedDaemonOwnsDispatchSessions(t *testing.T) {
	cfg := layout(t)
	cancel, result := start(t, cfg)
	defer func() { cancel(); stopped(t, result) }()
	client := Client{RuntimeDir: cfg.RuntimeDir}
	_, err := client.DispatchSessions(t.Context(), projectOne, tracking.TaskID(strings.Repeat("f", 32)))
	wantError(t, err, tracking.ErrNotFound)
	_, err = client.EndDispatchSession(t.Context(), "shipit-00000000-claude-1")
	wantError(t, err, tracking.ErrNotFound)
	if _, err := os.Lstat(filepath.Join(cfg.RuntimeDir, "tmux.sock")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("an idle daemon started a tmux server: %v", err)
	}
}

func TestTask76ClientRejectsMisshapenReplies(t *testing.T) {
	f := newDispatchFixture(t, false)
	request := f.dispatch()
	at := time.Date(2026, 12, 23, 9, 0, 0, 0, time.UTC)
	record := `{"id":"` + fmt.Sprintf("%016x", at.UnixNano()) + `-shipit-00000000-claude-1","session":"shipit-00000000-claude-1","project_id":"` + string(f.owner) +
		`","task_id":"` + string(f.task.ID) + `","harness":"claude","kind":"dispatch","phase":"` + string(f.task.Phase) +
		`","skill":"shipit-investigate","dispatch_token":"` + dispatchToken + `","dir":"DIR","started_at":"2026-12-23T09:00:00Z"}`
	record = strings.Replace(record, "DIR", f.repo, 1)
	ended := strings.Replace(record, `"started_at"`, `"ended_at":"2026-12-23T09:01:00Z","end":"overview","started_at"`, 1)
	reply := func(result string) string { return `{"version":1,"result":` + result + "}\n" }

	client, finish := processPeer(t, reply(record), nil)
	got, err := client.StartDispatchSession(t.Context(), request)
	finish()
	if err != nil || got.Session != "shipit-00000000-claude-1" {
		t.Fatalf("valid start reply: %+v, %v", got, err)
	}
	for name, change := range map[string][2]string{
		"another task":      {string(f.task.ID), strings.Repeat("e", 32)},
		"another harness":   {`"harness":"claude"`, `"harness":"codex"`},
		"another kind":      {`"kind":"dispatch"`, `"kind":"resume"`},
		"another phase":     {`"phase":"` + string(f.task.Phase) + `"`, `"phase":"build"`},
		"another skill":     {`"skill":"shipit-investigate"`, `"skill":"shipit-qa"`},
		"another token":     {dispatchToken, dispatchConversation},
		"another directory": {`"dir":"` + f.repo + `"`, `"dir":"/elsewhere"`},
		"a foreign session": {`"session":"shipit-00000000-claude-1"`, `"session":"persons-session"`},
		"an ended session":  {record, ended},
		"an unknown member": {`"harness":"claude"`, `"harness":"claude","argv":[]`},
	} {
		client, finish := processPeer(t, reply(strings.Replace(record, change[0], change[1], 1)), nil)
		got, err := client.StartDispatchSession(t.Context(), request)
		finish()
		if !errors.Is(err, ErrProtocol) || got.Session != "" {
			t.Errorf("start accepted %s: %+v, %v", name, got, err)
		}
	}
	resumed := strings.NewReplacer(`"kind":"dispatch"`, `"kind":"resume"`, `"skill":"shipit-investigate",`, "",
		`"dispatch_token":"`+dispatchToken+`"`, `"conversation":"33333333-3333-4333-8333-333333333333"`, `"harness":"claude"`, `"harness":"codex"`).Replace(record)
	client, finish = processPeer(t, reply(resumed), nil)
	_, err = client.StartDispatchSession(t.Context(), f.resume())
	finish()
	wantError(t, err, ErrProtocol)

	for name, tc := range map[string]struct {
		result string
		valid  bool
	}{
		"ended with its record": {`{"session":"shipit-00000000-claude-1","record":` + ended + `}`, true},
		"ended without one":     {`{"session":"shipit-00000000-claude-1"}`, true},
		"another session":       {`{"session":"shipit-00000000-claude-2"}`, false},
		"another's record":      {`{"session":"shipit-00000000-claude-1","record":` + strings.ReplaceAll(ended, "claude-1", "claude-2") + `}`, false},
		"an open record":        {`{"session":"shipit-00000000-claude-1","record":` + record + `}`, false},
		"an invalid record":     {`{"session":"shipit-00000000-claude-1","record":{}}`, false},
	} {
		client, finish := processPeer(t, reply(tc.result), nil)
		got, err := client.EndDispatchSession(t.Context(), "shipit-00000000-claude-1")
		finish()
		if tc.valid != (err == nil) || !tc.valid && (!errors.Is(err, ErrProtocol) || got.Session != "") {
			t.Errorf("end reply %s: %+v, %v", name, got, err)
		}
	}
	many := strings.Repeat(ended+",", tracking.MaxDispatchSessions) + ended
	for name, tc := range map[string]struct {
		result string
		valid  bool
	}{
		"records":             {`{"sessions":[` + ended + `,` + record + `],"more":false}`, true},
		"none":                {`{"sessions":null,"more":false}`, true},
		"another task's":      {`{"sessions":[` + strings.Replace(record, string(f.task.ID), strings.Repeat("e", 32), 1) + `],"more":false}`, false},
		"another project's":   {`{"sessions":[` + strings.Replace(record, string(f.owner), strings.Repeat("e", 64), 1) + `],"more":false}`, false},
		"an invalid record":   {`{"sessions":[{}],"more":false}`, false},
		"more than the bound": {`{"sessions":[` + many + `],"more":true}`, false},
	} {
		client, finish := processPeer(t, reply(tc.result), nil)
		got, err := client.DispatchSessions(t.Context(), f.owner, f.task.ID)
		finish()
		if tc.valid != (err == nil) || !tc.valid && (!errors.Is(err, ErrProtocol) || got.Sessions != nil) {
			t.Errorf("list reply %s: %+v, %v", name, got, err)
		}
	}
}

// tmux reuses the name of a session that ended. A start that follows the
// exit of a watched session, before the next look at tmux, still records
// that exit as observed.
func TestTask76StartSettlesTheSessionsThatExited(t *testing.T) {
	f := newDispatchFixture(t, false)
	ctx := t.Context()
	f.host.name = "shipit-00000000-claude-1"
	first, err := f.sessions.start(ctx, f.dispatch())
	resourceOK(t, err)
	f.host.exit(t, first.Session)
	second, err := f.sessions.start(ctx, f.dispatch())
	resourceOK(t, err)
	records := f.records(t)
	if open := f.open(t); len(open) != 1 || open[0].ID != second.ID || second.Session != first.Session ||
		records[1].ID != first.ID || records[1].End != tracking.DispatchEndExited {
		t.Fatalf("after the reuse: open %+v, records %+v", open, records)
	}
	// When tmux cannot be listed nothing is started and nothing is
	// concluded: the session of the open record may be running.
	f.host.exit(t, second.Session)
	f.host.lists = errors.New("tmux failed")
	before, _, _ := f.host.count()
	_, err = f.sessions.start(ctx, f.dispatch())
	resourceError(t, err, ErrDispatchHost)
	if specs, _, _ := f.host.count(); specs != before || len(f.open(t)) != 1 || f.open(t)[0].ID != second.ID {
		t.Fatalf("a start without a listing: %d started, open %+v", specs-before, f.open(t))
	}
	// Without a server the start goes on, since the first session starts
	// one, and the record that the name's reuse closes says only that its
	// end was not observed.
	f.host.lists = sessionhost.ErrNoServer
	third, err := f.sessions.start(ctx, f.dispatch())
	resourceOK(t, err)
	records = f.records(t)
	if open := f.open(t); len(open) != 1 || open[0].ID != third.ID || records[1].ID != second.ID || records[1].End != tracking.DispatchEndUnobserved {
		t.Fatalf("after the reuse without a server: open %+v, records %+v", open, records)
	}
}

func TestBatchDispatchChecksPhaseAndRevisionBeforeLaunch(t *testing.T) {
	f := newDispatchFixture(t, true)
	for _, change := range []func(*DispatchRequest){
		func(p *DispatchRequest) { p.Revision++ },
		func(p *DispatchRequest) { p.Phase = tracking.PhaseBuild },
	} {
		p := f.dispatch()
		p.Revision = f.task.Revision
		change(&p)
		if _, err := f.client.StartDispatchSession(t.Context(), p); !errors.Is(err, tracking.ErrConflict) {
			t.Fatalf("changed dispatch: %v", err)
		}
	}
	if len(f.records(t)) != 0 {
		t.Fatal("stale dispatch started a session")
	}
	p := f.dispatch()
	p.Revision = f.task.Revision
	record, err := f.client.StartDispatchSession(t.Context(), p)
	resourceOK(t, err)
	if record.TaskID != p.TaskID || record.DispatchToken != p.DispatchToken {
		t.Fatalf("record %+v", record)
	}
}
