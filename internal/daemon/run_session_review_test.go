package daemon

import (
	"errors"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/sessionhost"
	"github.com/contribyard/shipit/internal/store"
	"github.com/contribyard/shipit/internal/tracking"
)

// The regressions of the Task 81 review: F1 a hold that outlives its
// session, F2 a harness beyond the processes a check shows, S1 a harness
// installed under its version, S2 a workspace that is kept in silence.

// restart is a daemon that starts again and looks at the same tmux.
func (f *runSessionFixture) restart() {
	f.sessions = ownDispatchSessions(f.local, f.host)
	f.sessions.verify = f.resources.verifyContinuationWorkspace
	f.resources.dispatch = f.sessions
}

// workingProcess runs a process in dir until the test ends.
func workingProcess(t *testing.T, dir, path string, args ...string) *exec.Cmd {
	t.Helper()
	cmd := exec.Command(path, args...)
	cmd.Dir = dir
	resourceOK(t, cmd.Start())
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	return cmd
}

// F1. After a reboot, or a tmux that died with no daemon watching, another
// process has the ID of the server. It holds nothing.
func TestTask81ReviewAReusedServerPIDHoldsNothing(t *testing.T) {
	other := workingProcess(t, t.TempDir(), "/bin/sleep", "600")
	for name, listed := range map[string]error{"no server": sessionhost.ErrNoServer, "another server": nil, "no answer": errors.New("tmux failed")} {
		t.Run(name, func(t *testing.T) {
			f := newRunSessionFixture(t, "codex", false)
			f.host.server = other.Process.Pid
			_, err := f.sessions.openRun(t.Context(), f.request())
			resourceOK(t, err)
			f.restart()
			f.host.live, f.host.lists, f.host.server = nil, listed, 99
			f.sessions.reconcile(t.Context())
			if records := f.records(t); records[0].End != tracking.DispatchEndUnobserved {
				t.Fatalf("a reused process ID holds the run: %+v", records)
			}
			// The run opens again, and its workspace is free after it.
			f.host.lists = nil
			record, err := f.sessions.openRun(t.Context(), f.request())
			resourceOK(t, err)
			_, err = f.sessions.end(t.Context(), record.Session)
			resourceOK(t, err)
			f.removed(t)
		})
	}
}

// F1 with tmux itself: a server that lost its socket, and the sessions of
// which nobody can list, keeps the hold for as long as it runs. A person can
// end the record once nothing works in the checkout.
func TestTask81ReviewASurvivingServerKeepsTheHold(t *testing.T) {
	tmux := tmuxPath(t)
	f := newRunSessionFixture(t, "codex", true)
	f.sessions.gone = sessionhost.ServerGone
	socket, _ := realDispatchTmux(t, f.dispatchFixture, tmux)
	// The harness of the session works in the checkout.
	resourceOK(t, os.WriteFile(filepath.Join(filepath.Dir(socket), "launch.sh"),
		[]byte("#!/bin/sh\n/bin/rm -f \"$1\"\ncd '"+f.place.Worktree+"'\nexec /bin/sleep 600\n"), 0o700))
	ctx := t.Context()
	record, err := f.client.OpenRunSession(ctx, f.request())
	resourceOK(t, err)
	moved := socket + ".moved"
	resourceOK(t, os.Rename(socket, moved))
	t.Cleanup(func() { _ = exec.Command(tmux, "-S", moved, "kill-server").Run() })
	eventually(t, "the harness to work in the checkout", func() bool {
		processes, err := workspaceProcesses(f.place.Worktree)
		return err == nil && len(processes) != 0
	})
	f.sessions.reconcile(ctx)
	f.kept(t)
	_, err = f.client.EndDispatchSession(ctx, record.Session)
	resourceError(t, err, ErrRunProcess)
	f.kept(t)

	// The session ends while its server goes on with another one.
	resourceOK(t, exec.Command(tmux, "-S", moved, "new-session", "-d", "-s", "other", "/bin/sleep 600").Run())
	resourceOK(t, exec.Command(tmux, "-S", moved, "kill-session", "-t", "="+record.Session).Run())
	eventually(t, "the harness to end", func() bool {
		processes, err := workspaceProcesses(f.place.Worktree)
		return err == nil && len(processes) == 0
	})
	f.sessions.reconcile(ctx)
	f.kept(t)
	ended, err := f.client.EndDispatchSession(ctx, record.Session)
	resourceOK(t, err)
	if ended.Record == nil || ended.Record.End != tracking.DispatchEndOverview || len(f.open(t)) != 0 {
		t.Fatalf("the end of a lost session: %+v", ended)
	}
	f.removed(t)
}

// F1. The record of a session that cannot be found is offered to the person,
// who can end it unless something works in the checkout.
func TestTask81ReviewAPersonEndsALostSession(t *testing.T) {
	f := newRunSessionFixture(t, "codex", true)
	ctx := t.Context()
	lost := func() *tracking.DispatchSession {
		t.Helper()
		runs, err := f.client.TaskRuns(ctx, f.owner, f.task.ID)
		resourceOK(t, err)
		return runs.Lost
	}
	record, err := f.client.OpenRunSession(ctx, f.request())
	resourceOK(t, err)
	f.sessions.gone = func(int) bool { return false }
	f.sessions.reconcile(ctx)
	if got := lost(); got != nil {
		t.Fatalf("a running session is lost: %+v", got)
	}
	left := slices.Clone(f.host.live)
	f.host.exit(t, record.Session)
	// A tmux that cannot be asked says nothing about the session.
	f.host.lists, f.host.ends = errors.New("tmux failed"), errors.New("tmux failed")
	f.sessions.reconcile(ctx)
	if got := lost(); got != nil {
		t.Fatalf("a tmux that failed lost the session: %+v", got)
	}
	_, err = f.client.EndDispatchSession(ctx, record.Session)
	resourceError(t, err, ErrDispatchHost)
	f.kept(t)
	// Neither the missing socket nor another server proves the end.
	f.host.lists, f.host.ends = sessionhost.ErrNoServer, sessionhost.ErrNoServer
	f.sessions.reconcile(ctx)
	if got := lost(); got == nil || *got != record {
		t.Fatalf("lost session %+v, want %+v", got, record)
	}
	if got := f.sessions.lostSession(f.owner, tracking.TaskID(strings.Repeat("0", 32))); got != nil {
		t.Fatalf("another card has the lost session: %+v", got)
	}
	// Any process counts, listed among many or not, and so does a check
	// that failed.
	for _, scan := range []func(string) ([]tracking.LiveProcess, error){
		func(string) ([]tracking.LiveProcess, error) {
			return []tracking.LiveProcess{{PID: 8, Command: "node cli.js"}}, nil
		},
		func(string) ([]tracking.LiveProcess, error) { return nil, errors.New("no scan") },
	} {
		processesIn(t, scan)
		_, err = f.client.EndDispatchSession(ctx, record.Session)
		resourceError(t, err, ErrRunProcess)
		f.kept(t)
	}
	processesIn(t, func(string) ([]tracking.LiveProcess, error) { return nil, nil })
	// Found again, it is not lost.
	f.host.live, f.host.lists, f.host.ends = left, nil, nil
	f.sessions.reconcile(ctx)
	if got := lost(); got != nil {
		t.Fatalf("a session tmux lists is lost: %+v", got)
	}
	f.host.live, f.host.lists, f.host.ends = nil, sessionhost.ErrNoServer, sessionhost.ErrNoServer
	f.sessions.reconcile(ctx)
	ended, err := f.client.EndDispatchSession(ctx, record.Session)
	resourceOK(t, err)
	if ended.Record == nil || ended.Record.ID != record.ID || ended.Record.End != tracking.DispatchEndOverview || lost() != nil {
		t.Fatalf("the end of a lost session: %+v, still lost %+v", ended, lost())
	}
	_, err = f.client.EndDispatchSession(ctx, record.Session)
	resourceError(t, err, tracking.ErrNotFound)

	// A record whose start is not confirmed is settled by the looks alone.
	f.host.lists = nil
	_, err = f.local.RecordRunSession(ctx, tracking.DispatchSession{Session: runSessionName(f.run.ID), ProjectID: f.owner, TaskID: f.task.ID,
		Run: f.run.ID, Dir: f.place.Worktree}, f.task.Revision)
	resourceOK(t, err)
	_, err = f.client.EndDispatchSession(ctx, record.Session)
	resourceError(t, err, ErrDispatchHost)
	if len(f.open(t)) != 1 || lost() != nil {
		t.Fatalf("an unconfirmed record: open %+v, lost %+v", f.open(t), lost())
	}
	for range dispatchAbsentLooks {
		f.sessions.reconcile(ctx)
	}

	// Without the run's resources there is no checkout to look at.
	f.host.lists, f.host.ends = nil, nil
	record, err = f.client.OpenRunSession(ctx, f.request())
	resourceOK(t, err)
	f.host.live, f.host.ends = []sessionhost.Session{{ID: "shipit-other", Server: 43}}, sessionhost.ErrNotFound
	resourceOK(t, f.db.Write([]store.Change{{Namespace: "execution.resources." + string(f.owner), Key: string(f.run.ID), Value: []byte("{}")}},
		[]store.NewEvent{{Namespace: "fixture"}}))
	_, err = f.sessions.end(ctx, record.Session)
	resourceError(t, err, store.ErrCorrupt)
	if len(f.open(t)) != 1 {
		t.Fatal("a session was ended without its checkout being looked at")
	}
}

// F2. The bound of a check is for what a person is shown.
func TestTask81ReviewAHarnessBeyondTheShownProcessesIsSeen(t *testing.T) {
	f := newRunSessionFixture(t, "codex", true)
	var many []tracking.LiveProcess
	for pid := range tracking.MaxLiveProcesses {
		many = append(many, tracking.LiveProcess{PID: pid + 100, Command: "sleep 600"})
	}
	many = append(many, tracking.LiveProcess{PID: 900, Command: "node " + strings.Repeat("/long", 200) + "/codex resume"})
	processesIn(t, func(string) ([]tracking.LiveProcess, error) { return many, nil })
	f.refused(t, ErrRunProcess)
	bundle, err := f.local.GetRunResources(f.owner, f.run.ID)
	resourceOK(t, err)
	if check := inspectWorkspace(bundle); !check.Valid() || check.Outcome != tracking.ProcessCheckLive || len(check.Processes) != tracking.MaxLiveProcesses {
		t.Fatalf("check %+v", check)
	}
}

// F2 with the processes of this system. The harness is the last to start.
func TestTask81ReviewAHarnessAmongManyProcessesIsSeen(t *testing.T) {
	f := newRunSessionFixture(t, "codex", true)
	for range tracking.MaxLiveProcesses + 8 {
		workingProcess(t, f.place.Worktree, "/bin/sleep", "600")
	}
	record, err := f.client.OpenRunSession(t.Context(), f.request())
	resourceOK(t, err)
	_, err = f.client.EndDispatchSession(t.Context(), record.Session)
	resourceOK(t, err)
	codex := filepath.Join(t.TempDir(), "codex")
	resourceOK(t, os.WriteFile(codex, []byte("#!/bin/sh\necho ready\nread line\n"), 0o700))
	startedHarness(t, f, codex)
	_, err = f.client.OpenRunSession(t.Context(), f.request())
	resourceError(t, err, ErrRunProcess)
}

// startedHarness runs a script in the checkout of the run and waits until
// it, and no longer the test's own fork, is what the system shows.
func startedHarness(t *testing.T, f *runSessionFixture, path string) {
	t.Helper()
	cmd := exec.Command(path)
	cmd.Dir = f.place.Worktree
	in, err := cmd.StdinPipe()
	resourceOK(t, err)
	out, err := cmd.StdoutPipe()
	resourceOK(t, err)
	resourceOK(t, cmd.Start())
	t.Cleanup(func() { _ = in.Close(); _ = cmd.Process.Kill(); _ = cmd.Wait() })
	_, err = io.ReadFull(out, make([]byte, len("ready\n")))
	resourceOK(t, err)
}

// S1. Claude Code installs each release as a file named by its version and
// links claude to it. macOS names the process after that file.
func TestTask81ReviewAVersionNamedHarnessIsSeen(t *testing.T) {
	f := newRunSessionFixture(t, "claude", true)
	self, err := os.Executable()
	resourceOK(t, err)
	program, err := os.ReadFile(self)
	resourceOK(t, err)
	dir := t.TempDir()
	version := filepath.Join(dir, "2.1.341")
	resourceOK(t, os.WriteFile(version, program, 0o700))
	link := filepath.Join(dir, "claude")
	resourceOK(t, os.Symlink(version, link))
	t.Setenv("TASK81_VERSIONED_HARNESS", "1")
	cmd := exec.Command(link, "-test.run=^TestTask81ReviewVersionedHarnessProcess$")
	cmd.Dir = f.place.Worktree
	in, err := cmd.StdinPipe()
	resourceOK(t, err)
	out, err := cmd.StdoutPipe()
	resourceOK(t, err)
	resourceOK(t, cmd.Start())
	defer func() { _ = in.Close(); _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	_, err = io.ReadFull(out, make([]byte, len("ready\n")))
	resourceOK(t, err)
	_, err = f.client.OpenRunSession(t.Context(), f.request())
	resourceError(t, err, ErrRunProcess)

	// What lsof and ps report on macOS, also where ps shows no arguments.
	lsof := func(names string) func() ([]byte, error) {
		return func() ([]byte, error) { return []byte(names), nil }
	}
	found, err := lsofWorkspaceProcesses("/run", lsof("p7\nc2.1.341\nn/run\np8\ncnode\nn/run\np9\nccodex\nn/run\n"), func() map[int]string {
		return map[int]string{7: "claude --resume x", 8: "/bin/node /bin/codex", 10: "other"}
	})
	resourceOK(t, err)
	if want := []tracking.LiveProcess{{PID: 7, Command: "2.1.341 claude --resume x"}, {PID: 8, Command: "/bin/node /bin/codex"}, {PID: 9, Command: "codex"}}; !slices.Equal(found, want) {
		t.Fatalf("found %+v", found)
	}
}

// TestTask81ReviewVersionedHarnessProcess is the process of the test above
// and does nothing in an ordinary run.
func TestTask81ReviewVersionedHarnessProcess(t *testing.T) {
	if os.Getenv("TASK81_VERSIONED_HARNESS") != "" {
		_, _ = os.Stdout.WriteString("ready\n")
		_, _ = io.Copy(io.Discard, os.Stdin)
	}
}

// S2. A superseded workspace that stays because of a process, or because
// the processes could not be listed, is logged once and names its run.
func TestTask81ReviewAKeptWorkspaceIsLoggedOnce(t *testing.T) {
	f, worker, card, batch := autopilotRetentionFixture(t, time.Second)
	output := `{"type":"result","status":"success","continuation":{"session_id":"` + codexFixtureThread + `"}}` + "\n"
	first, old := batch(output, false)
	second, _ := batch(output, false)
	original := log.Writer()
	defer log.SetOutput(original)
	var logged strings.Builder
	log.SetOutput(&logged)
	clean := func(want ...string) {
		t.Helper()
		logged.Reset()
		for range 3 {
			resourceOK(t, worker.cleanupRun(t.Context(), second))
		}
		if got := strings.Count(logged.String(), "\n"); got != min(len(want), 1) || strings.Count(logged.String(), string(first.ID)) != got {
			t.Fatalf("logged %q", logged.String())
		}
		for _, part := range want {
			if !strings.Contains(logged.String(), part) {
				t.Fatalf("logged %q without %q", logged.String(), part)
			}
		}
	}
	// A session a person has open is not worth a line.
	card, err := f.local.GetTask(f.owner, card.ID)
	resourceOK(t, err)
	held, err := f.local.RecordRunSession(t.Context(), tracking.DispatchSession{Session: runSessionName(first.ID), ProjectID: f.owner,
		TaskID: card.ID, Run: first.ID, Dir: old.Worktree}, card.Revision)
	resourceOK(t, err)
	clean()
	_, err = f.local.EndDispatchSession(t.Context(), held.Session, tracking.DispatchEndExited)
	resourceOK(t, err)
	processesIn(t, func(string) ([]tracking.LiveProcess, error) {
		return []tracking.LiveProcess{{PID: 4711, Command: "node --token secret"}, {PID: 4712}}, nil
	})
	clean("kept the workspace of run "+string(first.ID), "process 4711 works in it")
	if strings.Contains(logged.String(), "secret") {
		t.Fatalf("the log shows a command line: %q", logged.String())
	}
	clean()
	// Another daemon says it again.
	runner, err := NewRunner(f.resources)
	resourceOK(t, err)
	worker.runner = runner
	processesIn(t, func(string) ([]tracking.LiveProcess, error) { return nil, errors.New("no lsof") })
	clean("kept the workspace of run "+string(first.ID), "the check for processes failed")
	processesIn(t, func(string) ([]tracking.LiveProcess, error) { return nil, nil })
	clean()
	if _, err := os.Stat(old.Worktree); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the workspace stays: %v", err)
	}
	if _, kept := runner.keptLogged.Load(first.ID); kept {
		t.Fatal("a removed workspace is remembered")
	}
}
