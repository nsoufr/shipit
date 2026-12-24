package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"syscall"
	"time"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/conversations"
	"github.com/contribyard/shipit/internal/daemon"
	"github.com/contribyard/shipit/internal/harness"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
	"github.com/contribyard/shipit/internal/tracking"
	"github.com/creack/pty"
	"golang.org/x/sys/unix"
	"golang.org/x/term"
	"strings"
	"testing"
)

func TestSessionCLIUsage(t *testing.T) {
	f := newCLIFixture(t)
	for _, action := range []string{"open", "status"} {
		t.Run(action, func(t *testing.T) {
			got := f.call(t, "session", action, "--help")
			if got.code != 0 || got.errOut != "" || !strings.Contains(got.out, "session "+action) {
				t.Fatalf("session %s help = %+v", action, got)
			}
			got = f.call(t, "session", action)
			if got.code != 2 || !strings.Contains(got.errOut, "Invalid arguments") {
				t.Fatalf("session %s without task = %+v", action, got)
			}
		})
	}
}

const cliNativeUUID = "0199a213-81c0-7800-8aa1-bbab2a035a53"

func TestSessionCLIInteractive(t *testing.T) {
	f := newCLIFixture(t)
	repo := filepath.Join(f.root, "repository")
	sessionOK(t, os.Mkdir(repo, 0700))
	gitFixture(t, repo, "init", "-q")
	gitFixture(t, repo, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-qm", "fixture", "--allow-empty")
	rev := exec.CommandContext(t.Context(), "git", "rev-parse", "HEAD")
	rev.Dir = repo
	commit, err := rev.Output()
	sessionOK(t, err)
	identity, err := project.Discover(t.Context(), repo)
	sessionOK(t, err)
	sessionOK(t, os.Mkdir(f.data, 0700))
	db, err := store.Open(filepath.Join(f.data, "shipit.db"))
	sessionOK(t, err)
	t.Cleanup(func() { _ = db.Close() })
	local := tracking.NewLocal(db, func() time.Time { return time.Date(2026, 9, 10, 11, 12, 0, 0, time.UTC) })
	_, err = local.CreateProject(identity.ID, tracking.ProjectDraft{Name: "native session project"})
	sessionOK(t, err)
	_, err = local.EnsureProjectRepository(identity)
	sessionOK(t, err)
	_, err = local.EnableProjectExecution(identity.ID, 0, "tester")
	sessionOK(t, err)
	task, err := local.CreateTask(identity.ID, tracking.NewTask{Title: "native continuation sample"})
	sessionOK(t, err)
	settings, err := config.Load(filepath.Join(f.config, "config.json"))
	sessionOK(t, err)
	claim, err := local.Reservations(settings).Reserve(identity.ID, task.ID, task.Revision)
	sessionOK(t, err)
	prior, err := local.BindRun(identity.ID, claim.ID, claim.Revision)
	sessionOK(t, err)
	resources, err := daemon.NewResources(local, f.data)
	sessionOK(t, err)
	owned, err := resources.Acquire(t.Context(), identity.ID, prior.ID, repo, strings.TrimSpace(string(commit)), nil)
	sessionOK(t, err)

	bin := filepath.Join(f.root, "synthetic-bin")
	sessionOK(t, os.Mkdir(bin, 0700))
	const script = `#!/bin/sh
set -eu
case "$*" in
--version) printf 'codex-cli 0.174.0\n'; exit ;;
"exec --help")
    printf '%s\n' 'Usage: codex exec [OPTIONS] [PROMPT]' '  [PROMPT] read from stdin' '  --json JSON output' '  --model <MODEL> Model' '  --sandbox <MODE>' '          [possible values: read-only, workspace-write]' '  --color <COLOR>' '          [possible values: never]'
    exit ;;
"resume --help")
    printf '%s\n' 'Usage: codex resume [OPTIONS] [SESSION_ID] [PROMPT]' '  --cd <DIR> Working root' '  --no-daemon Embedded'
    exit ;;
esac
if [ "$1" = exec ]; then
    printf '%s\n' '{"type":"thread.started","thread_id":"` + cliNativeUUID + `"}' '{"type":"turn.started"}' '{"type":"turn.completed","usage":{"input_tokens":1,"cached_input_tokens":0,"output_tokens":1,"reasoning_output_tokens":0}}'
    exit
fi
test "$#" = 5
test "$1" = resume
test "$2" = --no-daemon
test "$3" = --cd
test "$4" = "$(pwd -P)"
test "$5" = '` + cliNativeUUID + `'
test -t 0 && test -t 1 && test -t 2
test "$TERM" = xterm-256color
test -z "${OPENAI_API_KEY-}"
test -f native-owned-identity
printf 'READY %s\n' "$(stty size)"
IFS= read -r answer
case "$answer" in fail) printf 'provider failure\n' >&2; exit 19 ;; esac
attempt=0
while [ "$(stty size)" != "29 101" ] && [ "$attempt" -lt 50 ]; do
    sleep 0.02
    attempt=$((attempt + 1))
done
printf 'ACK %s %s\n' "$answer" "$(stty size)" >&2
`
	executable := filepath.Join(bin, "codex")
	sessionOK(t, os.WriteFile(executable, []byte(script), 0700))
	sessionOK(t, os.WriteFile(filepath.Join(owned.Worktree, "native-owned-identity"), nil, 0600))
	batch, err := harness.DiscoverCodex(t.Context(), executable)
	sessionOK(t, err)
	inv, err := batch.Invocation(harness.CodexRequest{Prompt: "fixture", Timeout: 3 * time.Second})
	sessionOK(t, err)
	runner, err := daemon.NewRunner(resources)
	sessionOK(t, err)
	previous, err := runner.Execute(t.Context(), identity.ID, prior.ID, prior.Revision, inv, nil)
	sessionOK(t, err)
	if previous.Completion == nil || previous.Completion.Result == nil ||
		previous.Completion.Result.Continuation.SessionID != cliNativeUUID {
		t.Fatalf("batch fixture lacks exact session ID: %+v", previous)
	}
	sessionOK(t, db.Close())

	daemonCmd := f.command(t, "daemon")
	daemonCmd.Env = append(daemonCmd.Env, "PATH="+bin+":"+os.Getenv("PATH"), "OPENAI_API_KEY=unforwardable-synthetic-key")
	stop := startCLIDaemon(t, daemonCmd, f.run)
	t.Run("Task60OwnedWorkspaceConversation", func(t *testing.T) {
		listed, err := project.ListedWorktrees(t.Context(), identity)
		sessionOK(t, err)
		if !slices.Contains(listed, owned.Worktree) {
			t.Fatalf("Git did not list the daemon-owned worktree %s among %v", owned.Worktree, listed)
		}
		t.Logf("Git lists the daemon-owned checkout: %s", owned.Worktree)
		codec := filepath.Join(f.root, "stores", "codex")
		for _, entry := range []struct{ id, dir string }{{cliNativeUUID, owned.Worktree}, {"11111111-1111-4111-8111-111111111111", repo}} {
			storeFile(t, filepath.Join(codec, "sessions", "2026", "09", "10", "rollout-"+entry.id+".jsonl"),
				storeLine(t, map[string]any{"type": "session_meta", "payload": map[string]string{"id": entry.id, "cwd": entry.dir}})+
					storeLine(t, map[string]any{"type": "event_msg", "payload": map[string]string{"type": "user_message", "message": "Shipit task " + string(task.ID)}}),
				time.Date(2026, 9, 10, 11, 12, 0, 0, time.UTC))
		}
		// Task 74: the daemon's own prompt in a run checkout is the run's
		// conversation, also after the run's worktree was removed.
		removed := tracking.RunID("run_" + strings.Repeat("f", 32))
		gone := filepath.Join(filepath.Dir(owned.Directory), string(removed), "checkout-"+string(removed))
		if _, err := os.Lstat(gone); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("removed checkout fixture exists: %v", err)
		}
		autopilot := map[string]tracking.RunID{"22222222-2222-4222-8222-222222222222": owned.RunID, "33333333-3333-4333-8333-333333333333": removed}
		for id, run := range autopilot {
			dir := owned.Worktree
			if run == removed {
				dir = gone
			}
			prompt := fmt.Sprintf("$shipit-delegate Shipit task %s in project %s (phase build, revision 2, run %s).\nUse the executable in SHIPIT_BIN with task report and --run-id %s to report the outcome.\n", task.ID, identity.ID, run, run)
			storeFile(t, filepath.Join(codec, "sessions", "2026", "09", "10", "rollout-"+id+".jsonl"),
				storeLine(t, map[string]any{"type": "session_meta", "payload": map[string]string{"id": id, "cwd": dir}})+
					storeLine(t, map[string]any{"type": "event_msg", "payload": map[string]string{"type": "user_message", "message": prompt}}),
				time.Date(2026, 9, 10, 11, 12, 0, 0, time.UTC))
		}
		overview, err := overviewCommand(t.Context(), globalOptions{configDir: f.config, dataDir: f.data, runtimeDir: f.run})
		sessionOK(t, err)
		found, err := overview.(overviewSession).conversationFinder(conversations.NewClaude(""), conversations.NewCodex(codec))(t.Context(), identity.ID, task.ID)
		sessionOK(t, err)
		// A conversation a person started in the daemon-owned worktree
		// stays out of the scan.
		if len(found) != 3 {
			t.Fatalf("conversation scan found %+v", found)
		}
		for _, c := range found {
			run, daemonRun := autopilot[c.ID]
			switch {
			case daemonRun && (c.Run != string(run) || c.Phase != "build" || c.Title != "shipit-delegate" || (run == removed) != (c.Dir == gone)):
				t.Errorf("autopilot conversation %+v, want run %s", c, run)
			case !daemonRun && (c.Dir != repo || c.Run != ""):
				t.Errorf("conversation scan included the daemon-owned worktree: %+v", c)
			}
		}
	})
	subject := []string{"--project-id", string(identity.ID), string(task.ID)}
	statusCmd := append([]string{"session", "status"}, subject...)
	openCmd := append([]string{"session", "open", "--run-id", string(prior.ID)}, subject...)
	initial := successJSON[tracking.NativeStatus](t, f, statusCmd...)
	if len(initial.Candidates) != 1 || initial.Candidates[0] != prior.ID || initial.Last != nil {
		t.Fatalf("initial status = %+v", initial)
	}
	if got := f.call(t, statusCmd...); got.code != 0 || !strings.Contains(got.out, "Selectable runs") {
		t.Fatalf("human initial status = %+v", got)
	}
	plain := f.command(t, append([]string{"--json"}, openCmd...)...)
	plain.Env = append(plain.Env, "TERM=")
	jsonError(t, runCommand(t, plain), 4, "native_terminal")
	plain = f.command(t, append([]string{"--json"}, openCmd...)...)
	plain.Env = append(plain.Env, "TERM=xterm-256color")
	plain.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	jsonError(t, runCommand(t, plain), 4, "native_terminal")

	cmd := f.command(t, openCmd...)
	p, out, errOut, wait := runNativeCLI(t, cmd)
	reader := bufio.NewReader(p)
	lines := cliReadUntil(t, reader, "READY 17 63")
	if !strings.Contains(lines, "READY 17 63") {
		t.Fatalf("initial terminal size absent: %q", lines)
	}
	if got := f.call(t, statusCmd...); got.code != 0 || !strings.Contains(got.out, "Ownership is held") {
		t.Fatalf("human held status = %+v", got)
	}
	sessionOK(t, pty.Setsize(p, &pty.Winsize{Rows: 29, Cols: 101}))
	// The synthetic provider waits for the size before returning its receipt.
	_, err = io.WriteString(p, "answer\n")
	sessionOK(t, err)
	if lines := cliReadUntil(t, reader, "ACK answer"); !strings.Contains(lines, "ACK answer 29 101") {
		t.Fatalf("input or resize did not reach provider: %q", lines)
	}
	sessionOK(t, wait())
	if errOut.Len() != 0 || !strings.Contains(out.String(), "exited (0)") {
		t.Fatalf("after native return stdout %q stderr %q", out, errOut)
	}

	cmd = f.command(t, append([]string{"--json"}, openCmd...)...)
	p, out, errOut, wait = runNativeCLI(t, cmd)
	reader = bufio.NewReader(p)
	cliReadUntil(t, reader, "READY")
	_, err = io.WriteString(p, "fail\n")
	sessionOK(t, err)
	cliReadUntil(t, reader, "provider failure")
	checkSessionCLIExit(t, wait(), out.String(), errOut.String(), 1, "native_exit_failed")

	cmd = f.command(t, append([]string{"--json"}, openCmd...)...)
	p, out, errOut, wait = runNativeCLI(t, cmd)
	cliReadUntil(t, bufio.NewReader(p), "READY")
	sessionOK(t, cmd.Process.Signal(syscall.SIGTERM))
	checkSessionCLIExit(t, wait(), out.String(), errOut.String(), 7, "native_reply_uncertain")
	stop(syscall.SIGTERM)

	db, err = store.Open(filepath.Join(f.data, "shipit.db"))
	sessionOK(t, err)
	local = tracking.NewLocal(db, nil)
	after, err := local.GetTask(identity.ID, task.ID)
	sessionOK(t, err)
	if !reflect.DeepEqual(after, task) {
		t.Fatalf("native input changed the workflow record: %+v", after)
	}
}

func sessionOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func runNativeCLI(t *testing.T, cmd *exec.Cmd) (*os.File, *bytes.Buffer, *bytes.Buffer, func() error) {
	t.Helper()
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	cmd.Env = append(cmd.Env, "TERM=xterm-256color")
	master, slave, err := pty.Open()
	sessionOK(t, err)
	t.Cleanup(func() {
		_ = slave.Close()
		_ = master.Close()
	})
	sessionOK(t, pty.Setsize(master, &pty.Winsize{Rows: 17, Cols: 63}))
	// The master reports the slave's settings, also on macOS, which revokes
	// the slave when the session it controls ends.
	initial, err := term.GetState(int(master.Fd()))
	sessionOK(t, err)
	cmd.Stdin = slave
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
	sessionOK(t, cmd.Start())
	done := make(chan error, 1)
	go func() { done <- cmd.Wait(); close(done) }()
	t.Cleanup(func() {
		select {
		case <-done:
		default:
			_ = cmd.Process.Kill()
			<-done
		}
	})
	return master, &out, &errOut, func() error {
		select {
		case err := <-done:
			restored, stateErr := term.GetState(int(master.Fd()))
			sessionOK(t, stateErr)
			if !reflect.DeepEqual(restored, initial) {
				t.Fatal("CLI did not restore the terminal's initial settings")
			}
			return err
		case <-time.After(5 * time.Second):
			t.Fatal("native CLI did not return")
			return nil
		}
	}
}

func cliReadUntil(t *testing.T, reader *bufio.Reader, match string) string {
	t.Helper()
	result := make(chan string, 1)
	go func() {
		var lines strings.Builder
		for {
			line, err := reader.ReadString('\n')
			lines.WriteString(line)
			if err != nil || strings.Contains(line, match) {
				break
			}
		}
		result <- lines.String()
	}()
	select {
	case got := <-result:
		if !strings.Contains(got, match) {
			t.Fatalf("native terminal output lacks %q: %q", match, got)
		}
		return got
	case <-time.After(5 * time.Second):
		t.Fatalf("native terminal timed out waiting for %q", match)
		return ""
	}
}

func checkSessionCLIExit(t *testing.T, err error, out, errOut string, code int, name string) {
	t.Helper()
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		t.Fatalf("expected CLI error, got %v", err)
	}
	jsonError(t, cliResult{exit.ExitCode(), out, errOut}, code, name)
}

func TestSessionCLIDiagnostics(t *testing.T) {
	f := newCLIFixture(t)
	owner := strings.Repeat("a", 64)
	task := strings.Repeat("b", 32)
	for _, args := range [][]string{
		{"session", "later"}, {"session", "status", "--run-id", "bad", task},
		{"session", "open", "--run-id", "bad", task}, {"session", "open", "--project-id", owner, "--repo", f.root, task},
	} {
		jsonError(t, f.call(t, append([]string{"--json"}, args...)...), 2, "invalid_arguments")
	}
	if got := f.call(t, "session"); got.code != 0 || got.out != sessionHelp {
		t.Fatalf("native session group help = %+v", got)
	}
	jsonError(t, f.call(t, "--json", "session", "status", "--project-id", "invalid", task), 4, "invalid_input")
	sessionOK(t, os.Mkdir(f.config, 0700))
	settings := filepath.Join(f.config, "config.json")
	sessionOK(t, os.WriteFile(settings, []byte("invalid JSON"), 0600))
	jsonError(t, f.call(t, "--json", "session", "status", "--project-id", owner, task), 1, "configuration_error")
	sessionOK(t, os.Remove(settings))

	open := []string{"--json", "session", "open", "--project-id", owner, task}
	status := []string{"session", "status", "--project-id", owner, task}
	for _, tt := range []struct {
		name, wire, code string
		exit             int
	}{
		{"missing", "session_missing", "native_missing", 5},
		{"ambiguous", "session_ambiguous", "native_ambiguous", 6},
		{"unsupported", "session_unsupported", "native_unsupported", 4},
		{"invalid", "session_invalid", "native_unsupported", 4},
		{"worktree", "session_workspace", "native_workspace", 6},
		{"busy", "session_busy", "native_busy", 6},
		{"limited", "session_client_limit", "native_busy", 6},
		{"no executable", "session_cli_unavailable", "native_cli", 1},
		{"wrong executable", "session_cli_incompatible", "native_cli", 1},
		{"terminal fault", "session_terminal", "native_terminal", 4},
		{"lost reply", "", "native_reply_uncertain", 7},
	} {
		t.Run(tt.name, func(t *testing.T) {
			peer, listener := f.withPeer(t, strings.ReplaceAll(tt.name, " ", "-"))
			await := servePeer(t, listener, func(conn *net.UnixConn, req requestFrame) error {
				if req.Method != "session.open" || req.Params["task_id"] != task || req.Params["terminal"] != "xterm-256color" {
					return fmt.Errorf("incorrect native open request: %+v", req)
				}
				if tt.wire == "" {
					return nil
				}
				_, err := fmt.Fprintf(conn, "R{\"version\":1,\"error\":%q}\n", tt.wire)
				return err
			})
			_, out, errOut, wait := runNativeCLI(t, peer.command(t, open...))
			waitErr := wait()
			checkSessionCLIExit(t, waitErr, out.String(), errOut.String(), tt.exit, tt.code)
			await()
		})
	}
	peer, listener := f.withPeer(t, "status-results")
	makeStatus := func(ids []tracking.RunID, more bool) func(*net.UnixConn, requestFrame) error {
		return func(conn *net.UnixConn, req requestFrame) error {
			if req.Method != "session.status" || req.Params["task_id"] != task {
				return fmt.Errorf("incorrect native status request: %+v", req)
			}
			result := tracking.NativeStatus{ProjectID: project.ID(owner), TaskID: tracking.TaskID(task), Candidates: ids, MoreCandidates: more}
			blob, err := json.Marshal(result)
			if err != nil {
				return err
			}
			_, err = fmt.Fprintf(conn, "{\"version\":1,\"result\":%s}\n", blob)
			return err
		}
	}
	ids := make([]tracking.RunID, tracking.MaxNativeCandidates)
	for i := range ids {
		ids[i] = tracking.RunID(fmt.Sprintf("run_%032d", i))
	}
	await := servePeer(t, listener, makeStatus([]tracking.RunID{}, false), makeStatus(ids, true))
	if got := peer.call(t, status...); got.code != 0 || !strings.Contains(got.out, "No verified continuation") {
		t.Fatalf("empty handoff status = %+v", got)
	}
	if got := peer.call(t, status...); got.code != 0 || !strings.Contains(got.out, "Additional verified runs exist") {
		t.Fatalf("bounded handoff status = %+v", got)
	}
	await()
}

func TestSessionCLIProcessReceipts(t *testing.T) {
	f := newCLIFixture(t)
	owner := project.ID(strings.Repeat("a", 64))
	task := tracking.TaskID(strings.Repeat("b", 32))
	run := tracking.RunID("run_" + strings.Repeat("c", 32))
	opened := time.Date(2026, 9, 10, 11, 12, 0, 0, time.UTC)
	for _, tt := range []struct {
		label   string
		state   tracking.NativeSessionState
		code    int
		problem string
	}{
		{"start failure", tracking.NativeStartFailed, 1, "native_start_failed"},
		{"uncertain exit", tracking.NativeUncertain, 7, "native_ownership_uncertain"},
		{"bad descriptor", tracking.NativeExited, 7, "native_reply_uncertain"},
		{"missing final reply", "", 7, "native_reply_uncertain"},
	} {
		t.Run(tt.label, func(t *testing.T) {
			peer, listener := f.withPeer(t, strings.ReplaceAll(tt.label, " ", "-"))
			var master, slave *os.File
			var err error
			if tt.label == "bad descriptor" {
				master, slave, err = os.Pipe()
			} else {
				master, slave, err = pty.Open()
			}
			sessionOK(t, err)
			defer master.Close()
			defer slave.Close()
			await := servePeer(t, listener, func(conn *net.UnixConn, req requestFrame) error {
				if req.Method != "session.open" {
					return fmt.Errorf("method %q", req.Method)
				}
				if tt.state == tracking.NativeStartFailed {
					if _, err := io.WriteString(conn, "R"); err != nil {
						return err
					}
				} else if _, _, err := conn.WriteMsgUnix([]byte("T"), unix.UnixRights(int(master.Fd())), nil); err != nil {
					return err
				}
				if tt.state == "" {
					// The client must restore its terminal on a disconnect.
					return nil
				}
				zero := 0
				got := tracking.NativeSession{
					NativeTarget: tracking.NativeTarget{ProjectID: owner, TaskID: task, RunID: run, Adapter: "codex", SessionID: cliNativeUUID, ResourceRevision: 2},
					AttemptID:    strings.Repeat("d", 32), State: tt.state, IntendedAt: opened, FinishedAt: opened,
				}
				if tt.state == tracking.NativeExited {
					got.ExitCode = &zero
				}
				blob, err := json.Marshal(got)
				if err != nil {
					return err
				}
				_, err = fmt.Fprintf(conn, "{\"version\":1,\"result\":%s}\n", blob)
				// A client given a non-terminal descriptor reports an uncertain
				// reply and may hang up before this final frame is written.
				if tt.label == "bad descriptor" && (errors.Is(err, syscall.EPIPE) || errors.Is(err, syscall.ECONNRESET)) {
					return nil
				}
				return err
			})
			cmd := peer.command(t, "--json", "session", "open", "--project-id", string(owner), string(task))
			_, out, errOut, wait := runNativeCLI(t, cmd)
			waitErr := wait()
			checkSessionCLIExit(t, waitErr, out.String(), errOut.String(), tt.code, tt.problem)
			await()
		})
	}
}

func TestSessionCLITerminalFailures(t *testing.T) {
	f := newCLIFixture(t)
	args := []string{"--json", "session", "open", "--project-id", strings.Repeat("a", 64), strings.Repeat("b", 32)}
	p, slave, err := pty.Open()
	sessionOK(t, err)
	defer p.Close()
	defer slave.Close()
	cmd := f.command(t, args...)
	cmd.Stdin = slave
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
	cmd.Env = append(cmd.Env, "TERM=xterm")
	jsonError(t, runCommand(t, cmd), 4, "native_terminal")

	if _, err := foregroundSize(-1); !errors.Is(err, daemon.ErrNativeTerminal) {
		t.Fatalf("failed input terminal accepted: %v", err)
	}
	if err := resizeNativeTerminal(-1, p); !errors.Is(err, unix.EBADF) {
		t.Fatalf("size read passed with closed input: %v", err)
	}
	closed, err := os.Open("/dev/null")
	sessionOK(t, err)
	sessionOK(t, closed.Close())
	if err := resizeNativeTerminal(int(slave.Fd()), closed); err == nil {
		t.Fatal("resized a closed terminal")
	}
	if err := resizeNativeTerminal(int(slave.Fd()), nil); err == nil {
		t.Fatal("resized a missing terminal")
	}
	if err := attachNativeTerminal(t.Context(), closed, nil, p, nil); !errors.Is(err, unix.EBADF) {
		t.Fatalf("setup accepted a closed input terminal: %v", err)
	}
	if err := attachNativeTerminal(t.Context(), slave, nil, closed, nil); err == nil {
		t.Fatal("setup accepted a closed provider terminal")
	}
	// Only the controlling terminal of the foreground job is opened.
	for _, path := range []string{filepath.Join(f.root, "missing"), "/dev/null", slave.Name()} {
		if _, _, _, err := openNativeTerminal(path); !errors.Is(err, daemon.ErrNativeTerminal) {
			t.Fatalf("opened %s: %v", path, err)
		}
	}
}

// providerPTY is a provider's terminal whose master is nonblocking, as the
// daemon client receives it.
func providerPTY(t *testing.T) (*os.File, *os.File) {
	t.Helper()
	master, slave, err := pty.Open()
	sessionOK(t, err)
	fd, err := unix.FcntlInt(master.Fd(), unix.F_DUPFD_CLOEXEC, 0)
	sessionOK(t, errors.Join(err, master.Close()))
	sessionOK(t, unix.SetNonblock(fd, true))
	provider := os.NewFile(uintptr(fd), "provider")
	t.Cleanup(func() { _ = provider.Close(); _ = slave.Close() })
	return provider, slave
}

func attachTestTerminal(ctx context.Context, tty, provider *os.File, done <-chan struct{}) error {
	keys, err := terminalKeys(tty, runtime.GOOS == "darwin")
	if err != nil {
		return err
	}
	defer keys.Close()
	return attachNativeTerminal(ctx, tty, keys, provider, done)
}

func TestSessionCLIAttachDrainAndOutputFailure(t *testing.T) {
	for _, scenario := range []string{"attached output failure", "trailing output", "canceled drain"} {
		t.Run(scenario, func(t *testing.T) {
			ttyMaster, tty, err := pty.Open()
			sessionOK(t, err)
			defer ttyMaster.Close()
			defer tty.Close()
			provider, slave := providerPTY(t)
			output := tty
			if scenario == "attached output failure" {
				output, err = os.OpenFile(tty.Name(), os.O_RDONLY|unix.O_NOCTTY, 0)
				sessionOK(t, err)
				defer output.Close()
			}
			initial, err := term.GetState(int(tty.Fd()))
			sessionOK(t, err)
			done := make(chan struct{})
			if scenario != "attached output failure" {
				close(done)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			wrote := make(chan error, 1)
			go func() {
				// Keep the slave open while the attachment recognizes the
				// final control frame and begins its short output drain.
				time.Sleep(20 * time.Millisecond)
				if scenario == "canceled drain" {
					cancel()
					wrote <- nil
					return
				}
				_, err := io.WriteString(slave, "final provider text\n")
				// macOS drops what is still unread when a nonblocking terminal
				// closes. A provider's exit waits for it, so this waits too.
				for unread := 1; err == nil && unread > 0; time.Sleep(time.Millisecond) {
					unread, err = unix.IoctlGetInt(int(slave.Fd()), unix.TIOCOUTQ)
				}
				wrote <- errors.Join(err, slave.Close())
			}()
			err = attachTestTerminal(ctx, output, provider, done)
			sessionOK(t, <-wrote)
			switch scenario {
			case "attached output failure":
				if !errors.Is(err, unix.EBADF) {
					t.Fatalf("output failure wasn't surfaced: %v", err)
				}
			case "trailing output":
				sessionOK(t, err)
				line := cliReadUntil(t, bufio.NewReader(ttyMaster), "final provider text")
				if strings.TrimSpace(line) != "final provider text" {
					t.Fatalf("trailing terminal output = %q", line)
				}
			case "canceled drain":
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("terminal drain ignored cancellation: %v", err)
				}
			}
			restored, err := term.GetState(int(tty.Fd()))
			sessionOK(t, err)
			if !reflect.DeepEqual(initial, restored) {
				t.Fatal("terminal modes changed after drain")
			}
		})
	}
}

// The bridge stops reading the terminal as soon as the provider's side has
// closed, so a key typed then belongs to whoever reads the terminal next.
func TestTask78SessionBridgeLeavesTheNextKey(t *testing.T) {
	for _, ended := range []string{"provider closed its terminal", "daemon reported the exit"} {
		t.Run(ended, func(t *testing.T) {
			ttyMaster, tty, err := pty.Open()
			sessionOK(t, err)
			defer ttyMaster.Close()
			defer tty.Close()
			provider, slave := providerPTY(t)
			done := make(chan struct{})
			attached := make(chan error, 1)
			go func() { attached <- attachTestTerminal(t.Context(), tty, provider, done) }()
			_, err = io.WriteString(ttyMaster, "for the provider\n")
			sessionOK(t, err)
			line := make([]byte, 64)
			n, err := slave.Read(line)
			if got := string(line[:n]); err != nil || got != "for the provider\n" {
				t.Fatalf("provider read %q, %v", got, err)
			}
			if ended == "provider closed its terminal" {
				// Without the bridge's leave, every key is taken from here.
				sessionOK(t, slave.Close())
				for deadline := time.Now().Add(5 * time.Second); ; {
					_, err = io.WriteString(ttyMaster, "k")
					sessionOK(t, err)
					time.Sleep(50 * time.Millisecond)
					ready := []unix.PollFd{{Fd: int32(tty.Fd()), Events: unix.POLLIN}}
					if n, _ := unix.Poll(ready, 0); n == 1 {
						break
					}
					if time.Now().After(deadline) {
						t.Fatal("the bridge kept taking keys after the provider's terminal closed")
					}
				}
			}
			close(done)
			sessionOK(t, <-attached)
			_, err = io.WriteString(ttyMaster, "next\n")
			sessionOK(t, err)
			next := make(chan string, 1)
			go func() {
				var got string
				for !strings.HasSuffix(got, "\n") {
					n, err := tty.Read(line)
					if got += string(line[:n]); err != nil {
						break
					}
				}
				next <- got
			}()
			select {
			case got := <-next:
				if strings.Trim(got, "k") != "next\n" {
					t.Fatalf("next reader got %q", got)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("the bridge took the next key")
			}
		})
	}
}

// personTerminal is a person's terminal as the CLI opens /dev/tty: a blocking
// descriptor, which here nobody reads until the test does.
func personTerminal(t *testing.T) (*os.File, *os.File) {
	t.Helper()
	master, slave := providerPTY(t)
	fd, err := unix.Open(slave.Name(), unix.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	sessionOK(t, err)
	tty := os.NewFile(uintptr(fd), "/dev/tty")
	t.Cleanup(func() { _ = tty.Close() })
	return master, tty
}

// A terminal that stopped reading holds the end of the session for a moment
// only, and nothing of the session is printed once the bridge has returned.
func TestTask78SessionBridgeLeavesAStoppedTerminal(t *testing.T) {
	for _, ended := range []string{"daemon reported the exit", "canceled"} {
		t.Run(ended, func(t *testing.T) {
			person, tty := personTerminal(t)
			provider, slave := providerPTY(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan struct{})
			attached := make(chan error, 1)
			go func() { attached <- attachTestTerminal(ctx, tty, provider, done) }()
			go func() { _, _ = slave.Write(bytes.Repeat([]byte("o"), 1<<20)) }()
			time.Sleep(300 * time.Millisecond)
			var want error
			if ended == "canceled" {
				want = context.Canceled
				cancel()
			} else {
				close(done)
			}
			select {
			case err := <-attached:
				if !errors.Is(err, want) {
					t.Fatalf("bridge returned %v, want %v", err, want)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("the bridge waits for a terminal that reads nothing")
			}
			// The terminal reads again. What the overview prints comes last.
			seen := make(chan string, 1)
			go func() {
				var text strings.Builder
				chunk := make([]byte, 4096)
				for {
					n, err := person.Read(chunk)
					if text.Write(chunk[:n]); err != nil {
						seen <- text.String()
						return
					}
				}
			}()
			_, err := io.WriteString(tty, "OVERVIEW")
			sessionOK(t, err)
			time.Sleep(300 * time.Millisecond)
			sessionOK(t, person.SetReadDeadline(time.Now()))
			if text := <-seen; !strings.HasSuffix(text, "OVERVIEW") {
				t.Fatalf("the session printed %d bytes over the overview", len(text)-strings.Index(text, "OVERVIEW")-len("OVERVIEW"))
			}
		})
	}
}

// A terminal slower than the provider still gets every byte once, in order.
func TestTask78SessionBridgeWaitsForASlowTerminal(t *testing.T) {
	person, tty := personTerminal(t)
	provider, slave := providerPTY(t)
	_, err := term.MakeRaw(int(slave.Fd()))
	sessionOK(t, err)
	done := make(chan struct{})
	attached := make(chan error, 1)
	go func() { attached <- attachTestTerminal(t.Context(), tty, provider, done) }()
	var want strings.Builder
	for line := 0; want.Len() < 300<<10; line++ {
		fmt.Fprintf(&want, "line %d\n", line)
	}
	wrote := make(chan error, 1)
	go func() {
		_, err := io.WriteString(slave, want.String())
		// As a provider's exit does on macOS, wait until its text was read.
		for unread := 1; err == nil && unread > 0; time.Sleep(time.Millisecond) {
			unread, err = unix.IoctlGetInt(int(slave.Fd()), unix.TIOCOUTQ)
		}
		err = errors.Join(err, slave.Close())
		close(done)
		wrote <- err
	}()
	var got strings.Builder
	chunk := make([]byte, 1024)
	sessionOK(t, person.SetReadDeadline(time.Now().Add(20*time.Second)))
	for got.Len() < want.Len() {
		n, err := person.Read(chunk)
		if got.Write(chunk[:n]); err != nil {
			t.Fatalf("terminal got %d of %d bytes: %v", got.Len(), want.Len(), err)
		}
		time.Sleep(time.Millisecond)
	}
	sessionOK(t, errors.Join(<-wrote, <-attached))
	if got.String() != want.String() {
		t.Fatal("the provider's text was changed on the way")
	}
}

// After the exit the limit is for a terminal that takes nothing: a slow one
// gets the text it was being given, however long it takes.
func TestTask78SessionOutputOutlastsTheLimitWhileTheTerminalReads(t *testing.T) {
	person, tty := personTerminal(t)
	_, err := term.MakeRaw(int(tty.Fd()))
	sessionOK(t, errors.Join(err, unix.SetNonblock(int(tty.Fd()), true)))
	done := make(chan struct{})
	close(done)
	want := bytes.Repeat([]byte("0123456789abcdef"), 200<<10/16)
	begin := time.Now()
	wrote := make(chan error, 1)
	go func() {
		n, err := terminalOutput{tty, t.Context(), done}.Write(want)
		if err == nil && (n != len(want) || time.Since(begin) < drainLimit) {
			err = fmt.Errorf("wrote %d of %d bytes in %v", n, len(want), time.Since(begin))
		}
		wrote <- err
	}()
	got := make([]byte, len(want))
	sessionOK(t, person.SetReadDeadline(time.Now().Add(20*time.Second)))
	for read := 0; read < len(got); time.Sleep(20 * time.Millisecond) {
		n, err := person.Read(got[read:min(read+4096, len(got))])
		if read += n; err != nil {
			t.Fatalf("terminal got %d of %d bytes: %v", read, len(got), err)
		}
	}
	sessionOK(t, <-wrote)
	if !bytes.Equal(got, want) {
		t.Fatal("the text was changed on the way")
	}
}

// Where keys are awaited with select, a descriptor it cannot take refuses the
// session before the daemon is asked: its keys could not be left in time.
func TestTask78SessionCLIWithTooManyOpenFiles(t *testing.T) {
	f, listener := newCLIFixture(t).withPeer(t, "many-files")
	_ = servePeer(t, listener, func(conn *net.UnixConn, _ requestFrame) error {
		_, err := io.WriteString(conn, "R{\"version\":1,\"error\":\"session_missing\"}\n")
		return err
	})
	cmd := f.command(t, "--json", "session", "open", "--project-id", strings.Repeat("a", 64), strings.Repeat("b", 32))
	null, err := os.Open("/dev/null")
	sessionOK(t, err)
	defer null.Close()
	for range 1100 {
		cmd.ExtraFiles = append(cmd.ExtraFiles, null)
	}
	_, out, errOut, wait := runNativeCLI(t, cmd)
	waitErr := wait()
	if runtime.GOOS != "darwin" {
		checkSessionCLIExit(t, waitErr, out.String(), errOut.String(), 5, "native_missing")
		return
	}
	checkSessionCLIExit(t, waitErr, out.String(), errOut.String(), 4, "native_terminal")
	if text := out.String() + errOut.String(); !strings.Contains(text, "too many open files") {
		t.Fatalf("refusal without its reason: %s", text)
	}
}

// The reader's own pipe takes the two descriptors after the terminal's.
func TestTask78SessionKeysNeedDescriptorsForSelect(t *testing.T) {
	_, low := personTerminal(t)
	for number, refused := range map[int]bool{unix.FD_SETSIZE - 3: false, unix.FD_SETSIZE - 2: true, 1100: true} {
		fd, err := unix.FcntlInt(low.Fd(), unix.F_DUPFD_CLOEXEC, number)
		sessionOK(t, err)
		if fd != number {
			t.Fatalf("descriptor %d, want %d", fd, number)
		}
		tty := os.NewFile(uintptr(fd), "/dev/tty")
		keys, err := terminalKeys(tty, true)
		if known := (problem{}); refused != errors.As(err, &known) || refused != (known.Code == "native_terminal") || refused != (keys == nil) {
			t.Errorf("descriptor %d: %v", number, err)
		}
		if keys != nil {
			sessionOK(t, keys.Close())
		}
		sessionOK(t, tty.Close())
	}
}

func TestSessionStatusNamesReleasedRunsAsHistory(t *testing.T) {
	text := formatNativeStatus(tracking.NativeStatus{TaskID: "task", Candidates: []tracking.RunID{},
		Released: []tracking.RunID{"run_released"}, MoreReleased: true})
	for _, want := range []string{
		"No verified continuation with a ready workspace.\n",
		"Released runs (workspace released; not resumable)\n  run_released\n",
		"Additional released runs are recorded.\n",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("status text misses %q: %s", want, text)
		}
	}
	if strings.Contains(text, "Selectable runs") {
		t.Fatalf("released run offered as selectable: %s", text)
	}
}

func TestSessionStatusDisplaysManagedRunsWithoutHandoff(t *testing.T) {
	text := formatNativeStatus(tracking.NativeStatus{
		TaskID: "task", Candidates: []tracking.RunID{}, History: []tracking.RunID{"live", "ended", "unknown"},
		MoreHistory: true,
		CandidateDetails: map[tracking.RunID]tracking.NativeCandidateDetails{
			"live": {Adapter: "codex", State: tracking.DaemonRunRunning, Manual: true},
			"ended": {Adapter: "codex", State: tracking.DaemonRunUnavailable, Outcome: tracking.RunFailed,
				Reason: "harness could not start"},
			"unknown": {Adapter: "claude", State: tracking.DaemonRunUncertain},
		},
	})
	for _, want := range []string{
		"Other daemon runs\n",
		"live · manual · codex · running\n",
		"ended · failed · codex · continuation unavailable\n    harness could not start\n",
		"unknown · claude · process status uncertain\n",
		"Additional daemon runs are recorded.\n",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("status text misses %q: %s", want, text)
		}
	}
	if strings.Contains(text, "Selectable runs") {
		t.Fatalf("display-only evidence offered for handoff: %s", text)
	}
}
