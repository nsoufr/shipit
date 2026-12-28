package daemon

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/harness"
	"github.com/contribyard/shipit/internal/sessionhost"
	"github.com/contribyard/shipit/internal/store"
	"github.com/contribyard/shipit/internal/tracking"
)

const codexProbe = `#!/bin/sh
set -eu
case "$*" in
--version) printf 'codex-cli 0.174.0\n'; exit ;;
"resume --help")
    printf 'Usage: codex resume [OPTIONS] [SESSION_ID] [PROMPT]\n  --cd <DIR> Working root\n  --no-daemon Run embedded\n'
    exit ;;
esac
`

func harnessFixture(t *testing.T, script string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "harness fixture")
	resourceOK(t, os.WriteFile(path, []byte(script), 0700))
	return path
}

func completedRunFixture(t *testing.T, f *resourceFixture, run tracking.Run, adapter, output string) OwnedResources {
	t.Helper()
	bundle, err := f.resources.Acquire(t.Context(), f.owner, run.ID, f.repo, f.commit, nil)
	resourceOK(t, err)
	runner, err := NewRunner(f.resources)
	resourceOK(t, err)
	inv := harness.Invocation{Adapter: adapter, Executable: "/bin/sh",
		Args: []string{"-c", "printf '%s' " + codexShellLiteral(output)}, Timeout: 4 * time.Second,
		Decode: harness.DecodeJSONEvent}
	got, err := runner.Execute(t.Context(), f.owner, run.ID, run.Revision, inv, nil)
	resourceOK(t, err)
	if got.Completion == nil || got.Completion.Outcome != tracking.HarnessSucceeded || !got.CapacityReleased {
		t.Fatalf("batch fixture completion = %+v", got)
	}
	return bundle
}

func batchResult(session string) string {
	return fmt.Sprintf("{\"type\":\"result\",\"status\":\"success\",\"continuation\":{\"session_id\":%q}}\n", session)
}

func serveFixture(t *testing.T, f *resourceFixture, cfg Config) Client {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "shipit-daemon-")
	resourceOK(t, err)
	t.Cleanup(func() { resourceOK(t, os.RemoveAll(dir)) })
	dir, err = filepath.EvalSymlinks(dir)
	resourceOK(t, err)
	path, err := socketPath(dir)
	resourceOK(t, err)
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	resourceOK(t, err)
	resourceOK(t, os.Chmod(path, 0600))
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- serve(ctx, listener, f.resources, cfg, f.db) }()
	t.Cleanup(func() {
		cancel()
		resourceOK(t, <-done)
	})
	return Client{RuntimeDir: dir}
}

// claudeProbe answers the same questions as codexProbe for Claude Code.
const claudeProbe = `#!/bin/sh
case "$1" in
--version) echo '2.1.341 (Claude Code)'; exit 0;;
--help) printf '%s\n' 'Usage: claude [options] [prompt]' '  -r, --resume [value]  Resume by session ID'; exit 0;;
esac
exit 9
`

// runSessionFixture is a dispatch fixture whose task has an ended autopilot
// run with a verified conversation and its own checkout.
type runSessionFixture struct {
	*dispatchFixture
	run   tracking.Run
	place OwnedResources
}

// gone is the evidence of ServerGone for the fake servers of these tests:
// 41 runs no more, and 42 ends with its last session, as tmux does.
func (h *dispatchHost) gone(pid int) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return pid == 41 || pid == 42 && len(h.live) == 0
}

func newRunSessionFixture(t *testing.T, adapter string, serve bool) *runSessionFixture {
	t.Helper()
	// macOS lists the processes of a workspace with lsof.
	lsof, err := exec.LookPath("lsof")
	f := &runSessionFixture{dispatchFixture: newDispatchFixture(t, serve)}
	if err == nil {
		resourceOK(t, os.Symlink(lsof, filepath.Join(f.bin, "lsof")))
	}
	f.host.server = 42
	f.sessions.gone = f.host.gone
	resourceOK(t, os.WriteFile(filepath.Join(f.bin, "codex"), []byte(codexProbe), 0700))
	resourceOK(t, os.WriteFile(filepath.Join(f.bin, "claude"), []byte(claudeProbe), 0700))
	session := codexFixtureThread
	if adapter == "claude" {
		session = claudeFixtureSession
	}
	f.run = f.resourceFixture.run(t, "Ended run")
	f.place = completedRunFixture(t, f.resourceFixture, f.run, adapter, batchResult(session))
	task, err := f.local.GetTask(f.owner, f.run.TaskID)
	resourceOK(t, err)
	f.task = task
	return f
}

func (f *runSessionFixture) request() RunSessionRequest {
	return RunSessionRequest{ProjectID: f.owner, TaskID: f.task.ID, RunID: f.run.ID, Revision: f.task.Revision}
}

// refused checks that an open failed for one reason and left nothing.
func (f *runSessionFixture) refused(t *testing.T, want error) {
	t.Helper()
	before, _, _ := f.host.count()
	_, err := f.client.OpenRunSession(t.Context(), f.request())
	resourceError(t, err, want)
	if after, _, _ := f.host.count(); after != before || len(f.open(t)) != 0 {
		t.Fatalf("a refused open left a session: %d started, open %+v", after-before, f.open(t))
	}
}

// kept checks that the open session of the run keeps its workspace.
func (f *runSessionFixture) kept(t *testing.T) {
	t.Helper()
	_, err := f.resources.Release(t.Context(), f.owner, f.run.ID)
	resourceError(t, err, tracking.ErrRunBusy)
	_, err = os.Stat(filepath.Join(f.place.Worktree, "payload"))
	resourceOK(t, err)
}

func (f *runSessionFixture) removed(t *testing.T) {
	t.Helper()
	_, err := f.resources.Release(t.Context(), f.owner, f.run.ID)
	resourceOK(t, err)
	_, err = os.Stat(f.place.Worktree)
	resourceError(t, err, os.ErrNotExist)
}

// processesIn replaces the scan of the processes that work in a checkout.
func processesIn(t *testing.T, scan func(string) ([]tracking.LiveProcess, error)) {
	t.Helper()
	previous := workspaceProcesses
	workspaceProcesses = scan
	t.Cleanup(func() { workspaceProcesses = previous })
}

func TestTask81OpensAnEndedRunInASession(t *testing.T) {
	t.Setenv("SHIPIT_BUILD_TOKEN_FIXTURE", "build-secret")
	t.Setenv("SHIPIT_FLOW_DIR", "/flow")
	t.Setenv("CLAUDE_CODE_DISABLE_BACKGROUND_TASKS", "0")
	for adapter, session := range map[string]string{"codex": codexFixtureThread, "claude": claudeFixtureSession} {
		t.Run(adapter, func(t *testing.T) {
			f := newRunSessionFixture(t, adapter, true)
			f.sessions.dirs = []string{"SHIPIT_RUNTIME_DIR=/run/shipit"}
			ctx := t.Context()
			record, err := f.client.OpenRunSession(ctx, f.request())
			resourceOK(t, err)
			want := tracking.DispatchSession{ID: record.ID, Session: "shipit-resume-" + string(f.run.ID), ProjectID: f.owner, TaskID: f.task.ID,
				Harness: adapter, Kind: tracking.DispatchKindResume, Phase: f.task.Phase, Conversation: session, Run: f.run.ID,
				Dir: f.place.Worktree, ServerPID: 42, StartedAt: record.StartedAt}
			if record != want || !record.Valid() {
				t.Fatalf("record %+v, want %+v", record, want)
			}
			spec := f.host.spec(t)
			argv := []string{filepath.Join(f.bin, "codex"), "resume", "--no-daemon", "--cd", f.place.Worktree, session}
			if adapter == "claude" {
				argv = []string{filepath.Join(f.bin, "claude"), "--resume", session}
			} else if slices.Contains(spec.Argv, "-c") {
				argv = slices.Insert(argv, 5, "-c", "tui.keymap.global.open_agents=[]")
			}
			if labels := (sessionhost.Labels{Project: string(f.owner), Task: string(f.task.ID), Harness: adapter, Kind: "resume",
				Phase: string(f.task.Phase), Conversation: session}); spec.Labels != labels || spec.Dir != f.place.Worktree ||
				!slices.Equal(spec.Argv, argv) || spec.StatusDir != "" {
				t.Fatalf("spec %+v", spec)
			}
			// The harness gets no variable the daemon keeps to itself.
			var own []string
			for _, entry := range spec.Env {
				if strings.HasPrefix(entry, "SHIPIT_") || strings.HasPrefix(entry, "PWD=") || strings.HasPrefix(entry, "CLAUDE_CODE_DISABLE_BACKGROUND") {
					own = append(own, entry)
				}
			}
			slices.Sort(own)
			env := []string{"CLAUDE_CODE_DISABLE_BACKGROUND_TASKS=1", "PWD=" + f.place.Worktree, "SHIPIT_RUNTIME_DIR=/run/shipit"}
			if adapter == "codex" {
				env[0] = "CLAUDE_CODE_DISABLE_BACKGROUND_TASKS=0"
			}
			if !slices.Equal(own, env) {
				t.Fatalf("session environment holds %q, want %q", own, env)
			}

			// Opened again, it is the same session: a client attaches.
			again, err := f.client.OpenRunSession(ctx, f.request())
			resourceOK(t, err)
			if started, _, _ := f.host.count(); again != record || started != 1 {
				t.Fatalf("a second open: %+v after %d starts", again, started)
			}
			f.kept(t)
			// Its end, seen by the watch, frees the workspace.
			f.host.exit(t, record.Session)
			f.sessions.reconcile(ctx)
			if records := f.records(t); len(records) != 1 || records[0].End != tracking.DispatchEndExited {
				t.Fatalf("records after the exit %+v", records)
			}
			f.removed(t)
			f.refused(t, tracking.ErrRunWorkspace)
			task, err := f.local.GetTask(f.owner, f.task.ID)
			resourceOK(t, err)
			if fmt.Sprintf("%+v", task) != fmt.Sprintf("%+v", f.task) {
				t.Fatalf("the session changed the task: %+v", task)
			}
		})
	}
}

func TestTask81RunSessionRefusals(t *testing.T) {
	f := newRunSessionFixture(t, "codex", true)
	ctx := t.Context()
	good := f.request()
	for _, change := range []func(*RunSessionRequest){
		func(p *RunSessionRequest) { p.ProjectID = "x" }, func(p *RunSessionRequest) { p.TaskID = "x" },
		func(p *RunSessionRequest) { p.RunID = "x" }, func(p *RunSessionRequest) { p.Revision = 0 },
	} {
		bad := good
		change(&bad)
		_, err := f.client.OpenRunSession(ctx, bad)
		resourceError(t, err, tracking.ErrInvalid)
		_, err = f.sessions.openRun(ctx, bad)
		resourceError(t, err, tracking.ErrInvalid)
	}
	// A client can name nothing else, such as a directory or a command.
	raw, code := f.sessions.serve(ctx, request{Method: dispatchOpenRun, Params: []byte(`{"project_id":"` + string(f.owner) + `","task_id":"` +
		string(f.task.ID) + `","run_id":"` + string(f.run.ID) + `","revision":1,"dir":"/elsewhere"}`)})
	if raw != nil || code != codeInvalidRequest {
		t.Fatalf("an open that names a directory: %v %q", raw, code)
	}
	f.task.Revision++
	f.refused(t, tracking.ErrConflict)
	f.task.Revision = good.Revision
	run := f.run.ID
	f.run.ID = tracking.RunID("run_" + strings.Repeat("0", 32))
	f.refused(t, tracking.ErrRunMissing)
	f.run.ID = run

	// The harness must offer the exact interface.
	codex := filepath.Join(f.bin, "codex")
	resourceOK(t, os.WriteFile(codex, []byte(strings.Replace(codexProbe, "0.174.0", "0.173.0", 1)), 0700))
	f.refused(t, harness.ErrNativeIncompatible)
	resourceOK(t, os.Remove(codex))
	f.refused(t, ErrDispatchHarness)
	resourceOK(t, os.WriteFile(codex, []byte(codexProbe), 0700))
	f.sessions.configFile = filepath.Join(filepath.Dir(f.repo), "launch.json")
	resourceOK(t, os.WriteFile(f.sessions.configFile, []byte(`{"version":1,"projects":{"`+string(f.owner)+
		`":{"roles":{},"launch":{"codex":{"default":{"add_dirs":["/missing/81"]}}}}}}`), 0600))
	f.refused(t, ErrDispatchLaunch)
	f.sessions.configFile = ""

	// Without a usable tmux there is no other way to open it.
	f.host.ready = errors.New("no tmux")
	f.refused(t, ErrDispatchTmux)
	f.host.ready = nil
	f.host.lists = errors.New("tmux failed")
	f.refused(t, ErrDispatchHost)
	f.host.lists = nil

	// The checkout must still be the one the daemon made.
	resourceOK(t, os.Rename(f.place.Worktree, f.place.Worktree+".moved"))
	f.refused(t, tracking.ErrRunWorkspace)
	resourceOK(t, os.Rename(f.place.Worktree+".moved", f.place.Worktree))
	git := filepath.Join(f.repo, ".git")
	resourceOK(t, os.Rename(git, git+".moved"))
	f.refused(t, tracking.ErrRunWorkspace)
	resourceOK(t, os.Rename(git+".moved", git))

	// Neither may the agent that ran there still work in it.
	for _, command := range []string{"codex", "/opt/bin/codex resume 1", "node /opt/bin/codex"} {
		processesIn(t, func(dir string) ([]tracking.LiveProcess, error) {
			if dir != f.place.Directory {
				t.Errorf("inspected %q", dir)
			}
			return []tracking.LiveProcess{{PID: 7, Command: "sleep 9"}, {PID: 8, Command: command}}, nil
		})
		f.refused(t, ErrRunProcess)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	_, err := f.sessions.openRun(canceled, good)
	resourceError(t, err, context.Canceled)
	if len(f.records(t)) != 0 {
		t.Fatalf("refused opens were recorded: %+v", f.records(t))
	}
	// Another process, or a scan that failed, does not hide a conversation.
	for _, failed := range []error{nil, errors.New("no scan")} {
		processesIn(t, func(string) ([]tracking.LiveProcess, error) {
			return []tracking.LiveProcess{{PID: 7, Command: "node server.js"}}, failed
		})
		record, err := f.client.OpenRunSession(ctx, good)
		resourceOK(t, err)
		_, err = f.client.EndDispatchSession(ctx, record.Session)
		resourceOK(t, err)
		// Both keep the workspace: what runs there would lose its files.
		_, err = f.resources.Release(ctx, f.owner, f.run.ID)
		resourceError(t, err, ErrWorkspaceLive)
	}
	processesIn(t, func(string) ([]tracking.LiveProcess, error) { return nil, nil })
	f.removed(t)
}

func TestTask81RunSessionGivesUpWithItsRequest(t *testing.T) {
	f := newRunSessionFixture(t, "codex", false)
	// The turn is taken by a start that does not end.
	resourceOK(t, f.sessions.acquire(t.Context()))
	ctx, cancel := context.WithCancel(t.Context())
	f.host.onReady = cancel
	_, err := f.sessions.openRun(ctx, f.request())
	if err == nil {
		t.Fatal("an open without its turn succeeded")
	}
	f.sessions.verify = func(context.Context, tracking.RunResources) error { return nil }
	ctx, cancel = context.WithCancel(t.Context())
	f.host.onReady = cancel
	_, err = f.sessions.openRun(ctx, f.request())
	resourceError(t, err, ErrDispatchHost)
	f.sessions.release()
	// The request ends while the daemon looks at tmux.
	f.host.onReady = nil
	ctx, cancel = context.WithCancel(t.Context())
	f.host.onList = cancel
	_, err = f.sessions.openRun(ctx, f.request())
	resourceError(t, err, ErrDispatchHost)
	f.host.onList = nil
	if started, _, _ := f.host.count(); started != 0 || len(f.records(t)) != 0 {
		t.Fatalf("an abandoned open started a session: %+v", f.records(t))
	}
	// The card changes after the review was checked and before the record.
	f.host.onList = func() {
		f.host.onList = nil
		_, err := f.local.UpdateTask(f.owner, f.task.ID, f.task.Revision, tracking.TaskDraft{Title: "Changed meanwhile", Priority: f.task.Priority})
		resourceOK(t, err)
	}
	_, err = f.sessions.openRun(t.Context(), f.request())
	resourceError(t, err, tracking.ErrConflict)
	resourceOK(t, f.db.Write([]store.Change{{Namespace: "tracking.dispatch_sessions_open", Key: "shipit-x", Value: []byte("broken")}},
		[]store.NewEvent{{Namespace: "fixture"}}))
	task, err := f.local.GetTask(f.owner, f.task.ID)
	resourceOK(t, err)
	f.task = task
	_, err = f.sessions.openRun(t.Context(), f.request())
	resourceError(t, err, store.ErrCorrupt)
}

// The hold is written before tmux is asked, so the workspace stays while
// the session starts and a second open finds the first.
func TestTask81ConcurrentOpensStartOneSession(t *testing.T) {
	f := newRunSessionFixture(t, "claude", true)
	f.host.entered, f.host.hold = make(chan struct{}), make(chan struct{})
	entered := f.host.entered
	type answer struct {
		record tracking.DispatchSession
		err    error
	}
	answers := make(chan answer, 3)
	for range 3 {
		go func() {
			record, err := f.client.OpenRunSession(t.Context(), f.request())
			answers <- answer{record, err}
		}()
	}
	<-entered
	f.kept(t)
	if open := f.open(t); len(open) != 1 || open[0].ServerPID != 0 {
		t.Fatalf("while the session starts: %+v", open)
	}
	f.host.entered = nil
	close(f.host.hold)
	for range 3 {
		got := <-answers
		resourceOK(t, got.err)
		if got.record.Session != runSessionName(f.run.ID) || got.record.ServerPID != 42 {
			t.Fatalf("an open answered %+v", got.record)
		}
	}
	if started, _, _ := f.host.count(); started != 1 || len(f.records(t)) != 1 {
		t.Fatalf("%d starts, records %+v", started, f.records(t))
	}
}

func TestTask81RunSessionStartFailures(t *testing.T) {
	f := newRunSessionFixture(t, "claude", false)
	ctx := t.Context()
	// tmux says that it created nothing.
	f.host.starts = errors.New("refused")
	_, err := f.sessions.openRun(ctx, f.request())
	resourceError(t, err, ErrDispatchHost)
	if records := f.records(t); len(records) != 1 || records[0].End != tracking.DispatchEndUnobserved {
		t.Fatalf("a failed start: %+v", records)
	}
	f.host.starts = nil

	// tmux may have created the session: it did, and the next open finds it.
	f.host.uncertain = errors.New("no answer")
	_, err = f.sessions.openRun(ctx, f.request())
	resourceError(t, err, ErrDispatchHost)
	f.kept(t)
	f.host.uncertain = nil
	record, err := f.sessions.openRun(ctx, f.request())
	resourceOK(t, err)
	if started, _, _ := f.host.count(); started != 1 || record.ServerPID != 42 {
		t.Fatalf("the created session was not found: %+v after %d starts", record, started)
	}
	_, err = f.sessions.end(ctx, record.Session)
	resourceOK(t, err)

	// It did not: the hold ends once tmux has answered often enough.
	f.host.uncertain, f.host.phantom = errors.New("no answer"), true
	_, err = f.sessions.openRun(ctx, f.request())
	resourceError(t, err, ErrDispatchHost)
	f.host.uncertain, f.host.phantom = nil, false
	f.host.lists = errors.New("tmux failed")
	for range 2 * dispatchAbsentLooks {
		f.sessions.reconcile(ctx)
	}
	f.kept(t)
	f.host.lists = sessionhost.ErrNoServer
	f.sessions.reconcile(ctx)
	f.host.lists = nil
	_, err = f.sessions.openRun(ctx, f.request())
	resourceError(t, err, tracking.ErrRunBusy)
	f.kept(t)
	f.sessions.reconcile(ctx)
	if len(f.open(t)) != 0 || len(f.sessions.absent) != 0 {
		t.Fatalf("a session that never was holds the run: %+v", f.open(t))
	}
	f.removed(t)
}

// A daemon that restarts keeps the hold until it observes the end.
func TestTask81RunSessionOutlivesItsDaemon(t *testing.T) {
	f := newRunSessionFixture(t, "codex", false)
	ctx := t.Context()
	restart := func() {
		f.sessions = ownDispatchSessions(f.local, f.host)
		f.sessions.verify = f.resources.verifyContinuationWorkspace
		f.sessions.gone = f.host.gone
		resourceOK(t, f.local.RecoverInterruptedExecutions(ctx))
	}
	record, err := f.sessions.openRun(ctx, f.request())
	resourceOK(t, err)
	restart()
	// Neither an unreachable tmux nor a missing socket ends it.
	for _, failed := range []error{errors.New("tmux failed"), sessionhost.ErrNoServer} {
		f.host.lists = failed
		for range 2 * dispatchAbsentLooks {
			f.sessions.reconcile(ctx)
		}
		f.kept(t)
	}
	_, err = f.sessions.openRun(ctx, f.request())
	resourceError(t, err, tracking.ErrRunBusy)
	f.host.lists = nil
	again, err := f.sessions.openRun(ctx, f.request())
	resourceOK(t, err)
	if again != record {
		t.Fatalf("after a restart %+v, want %+v", again, record)
	}
	restart()
	f.host.exit(t, record.Session)
	f.sessions.reconcile(ctx)
	if records := f.records(t); records[0].End != tracking.DispatchEndUnobserved {
		t.Fatalf("an end nobody saw: %+v", records)
	}

	// A daemon that stopped between the record and the start left no
	// session, and one that stopped right after the start left one.
	draft := tracking.DispatchSession{Session: runSessionName(f.run.ID), ProjectID: f.owner, TaskID: f.task.ID, Run: f.run.ID, Dir: f.place.Worktree}
	_, err = f.local.RecordRunSession(ctx, draft, f.task.Revision)
	resourceOK(t, err)
	restart()
	for range dispatchAbsentLooks {
		f.kept(t)
		f.sessions.reconcile(ctx)
	}
	record, err = f.sessions.openRun(ctx, f.request())
	resourceOK(t, err)
	// The record was closed without the session, as an older Shipit or a
	// lost database write can: the session is found, not started again.
	_, err = f.local.EndDispatchSession(ctx, record.Session, tracking.DispatchEndUnobserved)
	resourceOK(t, err)
	processesIn(t, func(string) ([]tracking.LiveProcess, error) {
		return []tracking.LiveProcess{{PID: 8, Command: "codex"}}, nil
	})
	started, _, _ := f.host.count()
	found, err := f.sessions.openRun(ctx, f.request())
	resourceOK(t, err)
	if now, _, _ := f.host.count(); now != started || found.Session != record.Session || found.ServerPID != 42 || found.ID == record.ID {
		t.Fatalf("the session that was left: %+v after %d more starts", found, now-started)
	}
	f.kept(t)

	// A confirmation that cannot be written is tried again at the next look.
	unwritten := found
	unwritten.Session = "shipit-other"
	if got := f.sessions.confirm(ctx, unwritten, 42); got != unwritten {
		t.Fatalf("a failed confirmation changed the record: %+v", got)
	}
}

// A conversation resumed from the overview, outside the run, and the
// session of the run exclude each other.
func TestTask81ARunConversationHasOneSession(t *testing.T) {
	f := newRunSessionFixture(t, "codex", true)
	ctx := t.Context()
	// Another conversation of the card does not matter to its run.
	other, err := f.client.StartDispatchSession(ctx, f.resume())
	resourceOK(t, err)
	resume := f.resume()
	resume.Conversation = codexFixtureThread
	plain, err := f.client.StartDispatchSession(ctx, resume)
	resourceOK(t, err)
	_, err = f.client.OpenRunSession(ctx, f.request())
	resourceError(t, err, tracking.ErrRunBusy)
	_, err = f.client.EndDispatchSession(ctx, plain.Session)
	resourceOK(t, err)
	record, err := f.client.OpenRunSession(ctx, f.request())
	resourceOK(t, err)
	started, _, _ := f.host.count()
	_, err = f.client.StartDispatchSession(ctx, resume)
	resourceError(t, err, tracking.ErrRunBusy)
	if now, _, _ := f.host.count(); now != started {
		t.Fatal("a refused resume started a session")
	}
	if open := f.open(t); !slices.Equal(open, []tracking.DispatchSession{record, other}) && !slices.Equal(open, []tracking.DispatchSession{other, record}) {
		t.Fatalf("open records %+v", open)
	}
}

// With tmux itself: one session per run, which holds the workspace until
// tmux says it ended.
func TestRunSessionSmoke(t *testing.T) {
	for _, adapter := range []string{"codex", "claude"} {
		t.Run(adapter, func(t *testing.T) {
			tmux := tmuxPath(t)
			f := newRunSessionFixture(t, adapter, true)
			f.sessions.gone = sessionhost.ServerGone
			_, names := realDispatchTmux(t, f.dispatchFixture, tmux)
			ctx := t.Context()
			record, err := f.client.OpenRunSession(ctx, f.request())
			resourceOK(t, err)
			again, err := f.client.OpenRunSession(ctx, f.request())
			resourceOK(t, err)
			if again != record || record.Harness != adapter || record.ServerPID <= 0 || !slices.Equal(names(), []string{runSessionName(f.run.ID)}) {
				t.Fatalf("record %+v, then %+v, live %q", record, again, names())
			}
			f.kept(t)
			ended, err := f.client.EndDispatchSession(ctx, record.Session)
			resourceOK(t, err)
			if ended.Record == nil || ended.Record.End != tracking.DispatchEndOverview || len(names()) != 0 {
				t.Fatalf("ended %+v, live %q", ended, names())
			}
			eventually(t, "the workspace to be free", func() bool {
				_, err := f.resources.Release(ctx, f.owner, f.run.ID)
				return err == nil
			})
		})
	}
}
