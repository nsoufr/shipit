package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/daemon"
	"github.com/contribyard/shipit/internal/harness"
	"github.com/contribyard/shipit/internal/overview"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/sessionhost"
	"github.com/contribyard/shipit/internal/store"
	"github.com/contribyard/shipit/internal/tracking"
	"github.com/creack/pty"
)

const cliConversation = "0199a213-81c0-7800-8aa1-bbab2a035a53"

func sessionOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// taskRuns reads the daemon's runs of a task, as the overview does.
func taskRuns(t *testing.T, f cliFixture, owner project.ID, id tracking.TaskID) tracking.TaskRuns {
	t.Helper()
	runs, err := daemon.Client{RuntimeDir: f.run}.TaskRuns(t.Context(), owner, id)
	sessionOK(t, err)
	return runs
}

// noTaskRuns checks that what a person started was not recorded as a run.
func noTaskRuns(t *testing.T, f cliFixture, owner project.ID, id tracking.TaskID) {
	t.Helper()
	if runs := taskRuns(t, f, owner, id); len(runs.Candidates) != 0 || len(runs.CandidateDetails) != 0 {
		t.Fatalf("a person's session was recorded as a run: %+v", runs)
	}
}

// runHarness is a fake Codex or Claude Code that resumes a conversation: it
// records its directory, arguments and the variables Shipit gave it, and
// answers each line until it is told to end. A file beside it, NAME.version,
// replaces its banner. It never calls a model.
const runHarness = `#!/bin/sh
case "$*" in
--version)
	if [ -f "$0.version" ]; then /bin/cat "$0.version"; exit; fi
	case "${0##*/}" in codex) echo 'codex-cli 0.174.0';; *) echo '2.1.341 (Claude Code)';; esac
	exit ;;
--help) printf '%s\n' 'Usage: claude [options] [prompt]' '  -r, --resume [value]  Resume by session ID'; exit ;;
"resume --help") printf '%s\n' 'Usage: codex resume [OPTIONS] [SESSION_ID] [PROMPT]' '  --cd <DIR> Working root' '  --no-daemon Embedded'; exit ;;
*" features list") exit ;;
esac
{ pwd -P; printf '%s\n' "$@"; } > "$0.args"
/usr/bin/env | /usr/bin/grep -E '^(SHIPIT_|CLAUDE_CODE_DISABLE_)' | LC_ALL=C /usr/bin/sort > "$0.env"
[ -t 0 ] && [ -t 1 ] && echo "RESUMED ${0##*/} on a terminal"
while IFS= read -r line; do
	case "$line" in
	size) echo "size is $(/bin/stty size)" ;;
	end) exit ;;
	*) echo "read <$line>" ;;
	esac
done
`

// endedRunFixture is a project with one card whose autopilot run ended with
// a verified conversation, a running daemon and a fake harness.
type endedRunFixture struct {
	cliFixture
	task          tracking.Task
	run           tracking.RunID
	repo          string
	checkout, bin string
	tmux, socket  string
	stop          func(os.Signal) cliResult
	// shown is the last overview conversation opened.
	shown *exec.Cmd
}

func newEndedRunFixture(t *testing.T, adapter string) *endedRunFixture {
	t.Helper()
	tmux, err := exec.LookPath("tmux")
	if err != nil {
		t.Fatalf("tmux must be on PATH for the background session tests: %v", err)
	}
	f := &endedRunFixture{cliFixture: newCLIFixture(t), tmux: tmux}
	var repo string
	repo, f.repo = prepareOnboardingRepo(t, f.cliFixture)
	output, err := exec.CommandContext(t.Context(), "git", "-C", repo, "rev-parse", "HEAD").Output()
	sessionOK(t, err)
	identity, err := project.Discover(t.Context(), f.repo)
	sessionOK(t, err)
	sessionOK(t, os.Mkdir(f.data, 0700))
	sessionOK(t, os.Mkdir(f.config, 0700))
	db, err := store.Open(filepath.Join(f.data, "shipit.db"))
	sessionOK(t, err)
	local := tracking.NewLocal(db, nil)
	_, err = local.CreateProject(identity.ID, tracking.ProjectDraft{Name: "Ended run fixture"})
	sessionOK(t, err)
	_, err = local.EnsureProjectRepository(identity)
	sessionOK(t, err)
	f.task, err = local.CreateTask(identity.ID, tracking.NewTask{Title: "Ended run fixture", OriginalReport: "Original from the CLI fixture", Phase: tracking.PhaseBacklog})
	sessionOK(t, err)
	_, err = local.EnableProjectExecution(identity.ID, 0, "fixture operator")
	sessionOK(t, err)
	settings, err := config.Load(filepath.Join(f.config, "config.json"))
	sessionOK(t, err)
	claim, err := local.Reservations(settings).Reserve(identity.ID, f.task.ID, f.task.Revision)
	sessionOK(t, err)
	run, err := local.BindRun(identity.ID, claim.ID, claim.Revision)
	sessionOK(t, err)
	f.run = run.ID
	resources, err := daemon.NewResources(local, f.data)
	sessionOK(t, err)
	owned, err := resources.Acquire(t.Context(), identity.ID, run.ID, repo, strings.TrimSpace(string(output)), nil)
	sessionOK(t, err)
	f.checkout = owned.Worktree
	runner, err := daemon.NewRunner(resources)
	sessionOK(t, err)
	ended, err := runner.Execute(t.Context(), identity.ID, run.ID, run.Revision, harness.Invocation{Adapter: adapter, Executable: "/bin/sh",
		Args:   []string{"-c", `printf '%s\n' '{"type":"result","status":"success","continuation":{"session_id":"` + cliConversation + `"}}'`},
		Decode: harness.DecodeJSONEvent, Timeout: 4 * time.Second}, nil)
	sessionOK(t, err)
	if ended.Completion == nil || ended.Completion.Outcome != tracking.HarnessSucceeded {
		t.Fatalf("the fixture run did not end: %+v", ended)
	}
	f.task, err = local.GetTask(identity.ID, f.task.ID)
	sessionOK(t, err)
	sessionOK(t, db.Close())
	prompt := fmt.Sprintf("$inspect Shipit task %s in project %s (phase backlog, revision 1, run %s).\n"+
		"Use the executable in SHIPIT_BIN with task report and --run-id %s to report the outcome.", f.task.ID, identity.ID, f.run, f.run)
	if adapter == "codex" {
		writeManagedCodexTranscript(t, f.cliFixture, cliConversation, f.checkout, prompt)
	} else {
		storeFile(t, filepath.Join(f.root, "stores", "claude", "projects", claudeSlug(f.checkout), cliConversation+".jsonl"),
			storeLine(t, map[string]any{"type": "user", "cwd": f.checkout, "timestamp": time.Now().UTC().Format(time.RFC3339Nano),
				"message": map[string]any{"role": "user", "content": prompt}}), time.Now())
	}

	f.bin = dispatchPath(t, f.cliFixture, "daemon-bin", map[string]string{adapter: runHarness})
	sessionOK(t, os.Symlink(tmux, filepath.Join(f.bin, "tmux")))
	f.socket = filepath.Join(f.cliFixture.run, "tmux.sock")
	t.Cleanup(func() { _ = exec.Command(tmux, "-S", f.socket, "kill-server").Run() })
	f.start(t)
	return f
}

// start runs a daemon as the shell of an autopilot agent would: with a
// credential, a build secret and the person's own Claude switches.
func (f *endedRunFixture) start(t *testing.T) {
	t.Helper()
	cmd := f.command(t, "daemon")
	cmd.Env = append(cmd.Env, "PATH="+f.bin+":/usr/bin:/bin", daemon.FlowLeaseEnv+"=run-credential", "SHIPIT_BUILD_TOKEN_FIXTURE=build-secret",
		"CLAUDE_CODE_DISABLE_AGENT_VIEW=0", "CLAUDE_CODE_DISABLE_BACKGROUND_TASKS=0")
	f.stop = startCLIDaemon(t, cmd, f.cliFixture.run)
}

// conversation opens an overview with path on PATH and presses Enter on the
// conversation of the run.
func (f *endedRunFixture) conversation(t *testing.T, path string) (func(string), func(string), func(uint16, uint16), func(int)) {
	t.Helper()
	cmd := f.command(t)
	cmd.Dir = f.repo
	cmd.Env = append(cmd.Env, "PATH="+path)
	f.shown = cmd
	expect, send, resize, wait := runOverviewTTY(t, cmd)
	expect("live · as of")
	expect(f.task.Title)
	send("\r")
	expect("Original report")
	send("v")
	expect("“inspect”")
	send("\r")
	return expect, send, resize, wait
}

// review is conversation with the review it opens on screen.
func (f *endedRunFixture) review(t *testing.T, path string) (func(string), func(string), func(uint16, uint16), func(int)) {
	t.Helper()
	expect, send, resize, wait := f.conversation(t, path)
	expect("Autopilot run " + string(f.run))
	return expect, send, resize, wait
}

func (f *endedRunFixture) records(t *testing.T) []tracking.DispatchSession {
	t.Helper()
	got, err := daemon.Client{RuntimeDir: f.cliFixture.run}.DispatchSessions(t.Context(), f.task.ProjectID, f.task.ID)
	sessionOK(t, err)
	return got.Sessions
}

func (f *endedRunFixture) live() string {
	out, _ := exec.Command(f.tmux, "-S", f.socket, "list-sessions", "-F", "#{session_name}").Output()
	return string(out)
}

// Enter on a ready run resumes its conversation in its own checkout, in a
// session that outlives the overview and the daemon, and a second open of
// the run shows that session.
func TestOverviewRunSessionCLISmoke(t *testing.T) {
	for _, adapter := range []string{"codex", "claude"} {
		t.Run(adapter, func(t *testing.T) {
			f := newEndedRunFixture(t, adapter)
			name := overview.Harness(adapter).Name()
			session := "shipit-resume-" + string(f.run)
			resumed := "RESUMED " + adapter + " on a terminal"
			detach := func(send func(string)) {
				time.Sleep(500 * time.Millisecond)
				send("\x1b[1;2D")
			}
			expect, send, resize, wait := f.review(t, f.bin)
			_, otherSend, _, otherWait := f.review(t, f.bin)
			if len(f.records(t)) != 0 || f.live() != "" {
				t.Fatal("a review started a session")
			}
			send("\r")
			expect(resumed)
			args, err := os.ReadFile(filepath.Join(f.bin, adapter+".args"))
			sessionOK(t, err)
			want := []string{f.checkout, "--resume", cliConversation}
			if adapter == "codex" {
				want = []string{f.checkout, "resume", "--no-daemon", "--cd", f.checkout, "-c", "tui.keymap.global.open_agents=[]", cliConversation}
			}
			if got := strings.Split(strings.TrimSuffix(string(args), "\n"), "\n"); !slices.Equal(got, want) {
				t.Fatalf("%s started with %q, want %q", name, got, want)
			}
			env, err := os.ReadFile(filepath.Join(f.bin, adapter+".env"))
			sessionOK(t, err)
			switches := "CLAUDE_CODE_DISABLE_AGENT_VIEW=0\nCLAUDE_CODE_DISABLE_BACKGROUND_TASKS=0\n"
			if adapter == "claude" {
				switches = "CLAUDE_CODE_DISABLE_AGENT_VIEW=1\nCLAUDE_CODE_DISABLE_BACKGROUND_TASKS=1\n"
			}
			directories := []string{"SHIPIT_CONFIG_DIR", "SHIPIT_DATA_DIR", "SHIPIT_RUNTIME_DIR", "SHIPIT_CLAUDE_CONFIG_DIR", "SHIPIT_CODEX_HOME"}
			for line := range strings.Lines(string(env)) {
				if key, _, _ := strings.Cut(line, "="); strings.HasPrefix(key, "SHIPIT_") && !slices.Contains(directories, key) {
					t.Fatalf("the session has %q", key)
				}
			}
			if !strings.HasPrefix(string(env), switches) || !strings.Contains(string(env), "SHIPIT_RUNTIME_DIR="+f.cliFixture.run+"\n") {
				t.Fatalf("the session's variables:\n%s", env)
			}
			send("typed in the overview\r")
			expect("read <typed in the overview>")
			resize(29, 101)
			send("size\r")
			expect("size is ")

			// The other overview reviewed the same run: it is shown the
			// session that is already open.
			otherSend("\r")
			waitSessions(t, func() bool {
				out, _ := exec.Command(f.tmux, "-S", f.socket, "list-clients").Output()
				return strings.Count(string(out), "\n") == 2
			})
			records := f.records(t)
			if len(records) != 1 || f.live() != session+"\n" {
				t.Fatalf("two opens left %+v and %q", records, f.live())
			}
			first := records[0]
			if first.Run != f.run || first.Session != session || first.Harness != adapter || first.Conversation != cliConversation ||
				first.Dir != f.checkout || first.Kind != tracking.DispatchKindResume || first.ServerPID <= 0 || first.End != "" {
				t.Fatalf("record %+v", first)
			}
			detach(otherSend)
			time.Sleep(200 * time.Millisecond)
			otherSend("q")
			otherWait(0)
			detach(send)
			expect(name + " is still running")
			send("q")
			wait(0)

			// The session and its record outlive the daemon. Enter attaches.
			if got := f.call(t, "daemon", "kill"); got.code != 0 {
				t.Fatalf("daemon kill: %+v", got)
			}
			f.start(t)
			if got := f.records(t); len(got) != 1 || got[0] != first || f.live() != session+"\n" {
				t.Fatalf("after a restart: %+v, %q", got, f.live())
			}
			cmd := f.command(t)
			cmd.Dir = f.repo
			cmd.Env = append(cmd.Env, "PATH="+f.bin)
			expect, send, _, wait = runOverviewTTY(t, cmd)
			expect("● " + name)
			send("\r")
			expect("Original report")
			send("v")
			expect("live")
			send("\r")
			expect("Shift+← returns to Shipit")
			send("end\r")
			expect(name + " session ended")
			waitSessions(t, func() bool { return f.records(t)[0].End == tracking.DispatchEndExited })

			// The run opens again, and x ends it through the daemon.
			expect("“inspect”")
			send("\r")
			expect("Autopilot run " + string(f.run))
			send("\r")
			expect(resumed)
			detach(send)
			expect(name + " is still running")
			send("x")
			expect("End " + name + " session")
			send("y")
			expect("session ended")
			records = f.records(t)
			if len(records) != 2 || records[0].Run != f.run || records[0].End != tracking.DispatchEndOverview || f.live() != "" {
				t.Fatalf("after x: %+v, %q", records, f.live())
			}
			send("q")
			wait(0)
		})
	}
}

func waitSessions(t *testing.T, done func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !done(); time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the sessions did not reach the expected state")
		}
	}
}

// A run that cannot be reopened says why in the overview and starts nothing.
func TestOverviewRunSessionRefusals(t *testing.T) {
	f := newEndedRunFixture(t, "codex")
	codex := filepath.Join(f.bin, "codex")
	// The card changed after the review.
	expect, send, _, wait := f.review(t, f.bin)
	successJSON[tracking.Task](t, f.cliFixture, "task", "update", "--project-id", string(f.task.ProjectID), "--task-id", string(f.task.ID),
		"--revision", fmt.Sprint(f.task.Revision), "--title", "Another title")
	send("\r")
	expect("Review the run again.")
	again := func() {
		t.Helper()
		expect("“inspect”")
		send("\r")
		expect("Autopilot run " + string(f.run))
		send("\r")
	}
	sessionOK(t, os.WriteFile(codex+".version", []byte("codex-cli 0.173.0\n"), 0600))
	again()
	expect("Codex 0.174.0 or later")
	sessionOK(t, os.WriteFile(codex+".version", []byte("codex-cli 0.179.0\n"), 0600))
	sessionOK(t, os.Rename(codex, codex+"-moved"))
	again()
	expect("not on PATH for the Shipit daemon")
	send("q")
	wait(0)
	sessionOK(t, os.Rename(codex+"-moved", codex))

	// Without tmux the overview offers no session for a run.
	f.task.Title = "Another title"
	expect, send, _, wait = f.conversation(t, dispatchPath(t, f.cliFixture, "no-tmux", map[string]string{"codex": runHarness}))
	expect("Reopening an autopilot run needs tmux 3 or later on PATH.")
	send("\r")
	send("\x1b")
	expect("“inspect”")
	send("q")
	wait(0)
	if got := f.records(t); len(got) != 0 || f.live() != "" {
		t.Fatalf("a refusal left %+v and %q", got, f.live())
	}
	if _, err := os.Stat(codex + ".args"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a refusal started Codex: %v", err)
	}

	// A later release opens it.
	expect, send, _, wait = f.review(t, f.bin)
	send("\r")
	expect("RESUMED codex on a terminal")
	send("end\r")
	expect("Codex session ended")
	// An overview interrupted while it shows a session leaves with it.
	expect("“inspect”")
	send("\r")
	expect("Autopilot run " + string(f.run))
	send("\r")
	expect("RESUMED codex on a terminal")
	sessionOK(t, f.shown.Process.Signal(os.Interrupt))
	time.Sleep(500 * time.Millisecond)
	send("end\r")
	wait(130)
	if got := f.stop(syscall.SIGTERM); got.code != 0 {
		t.Fatalf("daemon: %+v", got)
	}
}

func TestRunSessionRefusalReasons(t *testing.T) {
	for _, tt := range []struct {
		err  error
		code string
		want string
	}{
		{tracking.ErrRunBusy, "run_busy", "already open in another session"},
		{tracking.ErrRunMissing, "run_missing", "no verified conversation"},
		{errors.Join(tracking.ErrRunWorkspace, tracking.ErrConflict), "run_workspace", "The run's checkout is released"},
		{daemon.ErrRunProcess, "run_process", "A Codex process still runs"},
		{harness.ErrNativeIncompatible, "run_cli", "Resuming the run needs Codex 0.174.0 or later, or Claude Code"},
		{tracking.ErrConflict, "run_conflict", "Review the run again."},
		{daemon.ErrDispatchHarness, "dispatch_cli", "Codex is not on PATH for the Shipit daemon."},
		{daemon.ErrUnavailable, "dispatch_daemon", "not answering"},
	} {
		if got := runRefusal(tt.err, "Codex"); got.Code != tt.code || !strings.Contains(got.Message, tt.want) {
			t.Errorf("%v: %+v, want %s with %q", tt.err, got, tt.code, tt.want)
		}
	}
	// A plain resume of a conversation that is open for its run.
	if got := dispatchRefusal(tracking.ErrRunBusy, "Codex", true); got.Code != "dispatch_open" || !strings.Contains(got.Message, "reopened its autopilot run") {
		t.Fatalf("plain resume: %+v", got)
	}
	// The overview never opens a run in the foreground itself.
	_, _, err := openRun(t.Context(), sessionhost.NewForeground(), overview.Reopen{Run: "run"})
	var known problem
	if !errors.As(err, &known) || known.Code != "run_tmux" {
		t.Fatalf("without background sessions: %v", err)
	}
	// A daemon that does not answer.
	runtime := shortTempDir(t)
	_, _, err = openRun(t.Context(), daemonHost{client: daemon.Client{RuntimeDir: runtime}}, overview.Reopen{ProjectID: project.ID(strings.Repeat("a", 64)),
		TaskID: tracking.TaskID(strings.Repeat("b", 32)), Run: "run_" + tracking.RunID(strings.Repeat("c", 32)), Revision: 1})
	if !errors.As(err, &known) || known.Code != "dispatch_daemon" {
		t.Fatalf("without a daemon: %v", err)
	}
}

// The overview opens only in the foreground of a terminal that has a size.
func TestForegroundSize(t *testing.T) {
	if _, err := foregroundSize(-1); !errors.Is(err, overviewTerminal) {
		t.Fatalf("closed terminal: %v", err)
	}
	f := newCLIFixture(t)
	master, slave, err := pty.Open()
	sessionOK(t, err)
	defer master.Close()
	defer slave.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, f.binary, f.command(t).Args[1:]...)
	cmd.Env = append(f.command(t).Env, "TERM=xterm")
	cmd.Stdin, cmd.Stdout = slave, slave
	var stderr strings.Builder
	cmd.Stderr = &stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
	err = cmd.Run()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 4 || !strings.Contains(stderr.String(), "foreground terminal") {
		t.Fatalf("terminal without a size: %v, %q", err, stderr.String())
	}
}

// Task 81 review, F1. A session that tmux no longer lists while its server
// still runs holds the card. The overview shows it, and x ends it once
// nothing works in the checkout.
func TestOverviewEndsALostRunSession(t *testing.T) {
	f := newEndedRunFixture(t, "codex")
	expect, send, _, wait := f.review(t, f.bin)
	send("\r")
	expect("RESUMED codex on a terminal")
	time.Sleep(500 * time.Millisecond)
	send("\x1b[1;2D")
	expect("Codex is still running")
	send("q")
	wait(0)
	// Something removed the server's socket file, as macOS does in /tmp.
	moved := f.socket + ".moved"
	sessionOK(t, os.Rename(f.socket, moved))
	t.Cleanup(func() { _ = exec.Command(f.tmux, "-S", moved, "kill-server").Run() })
	waitSessions(t, func() bool { return taskRuns(t, f.cliFixture, f.task.ProjectID, f.task.ID).Lost != nil })

	expect, send, _, wait = f.conversation(t, f.bin)
	expect("Autopilot run " + string(f.run))
	send("\r")
	expect("with x, and try again.")
	expect("session lost")
	end := func() {
		t.Helper()
		send("x")
		expect("End lost Codex session")
		send("y")
	}
	end()
	expect("Could not end the lost Codex session")
	if records := f.records(t); len(records) != 1 || records[0].End != "" {
		t.Fatalf("a surviving harness lost its hold: %+v", records)
	}
	sessionOK(t, exec.Command(f.tmux, "-S", moved, "new-session", "-d", "-s", "other", "/bin/sleep 600").Run())
	sessionOK(t, exec.Command(f.tmux, "-S", moved, "kill-session", "-t", "=shipit-resume-"+string(f.run)).Run())
	time.Sleep(500 * time.Millisecond)
	end()
	// The terminal gets only what differs from "Could not end …".
	expect("dex session ended")
	if records := f.records(t); records[0].End != tracking.DispatchEndOverview {
		t.Fatalf("after x: %+v", records)
	}
	send("q")
	wait(0)
}
