package daemon

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/harness"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/tracking"
	"github.com/creack/pty"
	"golang.org/x/sys/unix"
)

const nativeCodexProbe = `#!/bin/sh
set -eu
case "$*" in
--version) printf 'codex-cli 0.174.0\n'; exit ;;
"resume --help")
    printf 'Usage: codex resume [OPTIONS] [SESSION_ID] [PROMPT]\n  --cd <DIR> Working root\n  --no-daemon Run embedded\n'
    exit ;;
esac
`

func nativeFixturePath(t *testing.T, script string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "native fixture")
	resourceOK(t, os.WriteFile(path, []byte(script), 0700))
	return path
}

func completedNativeFixture(t *testing.T, f *resourceFixture, run tracking.Run, adapter, output string) OwnedResources {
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

func nativeResult(session string) string {
	return fmt.Sprintf("{\"type\":\"result\",\"status\":\"success\",\"continuation\":{\"session_id\":%q}}\n", session)
}

func serveNativeFixture(t *testing.T, f *resourceFixture, cfg Config) Client {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "shipit-native-")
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

func nativeOpen(ctx context.Context, c Client, owner project.ID, task tracking.TaskID, run tracking.RunID,
	attach func(*os.File, <-chan struct{}) error) (tracking.NativeSession, error) {
	return c.OpenNativeSession(ctx, owner, task, run, "xterm-256color", 23, 97, attach)
}

func noNativeInteraction(_ *os.File, _ <-chan struct{}) error { return nil }

func TestNativeSessionSmoke(t *testing.T) {
	f := newResourceFixture(t)
	run := f.run(t, "native continuation")
	bundle, err := f.resources.Acquire(t.Context(), f.owner, run.ID, f.repo, f.commit, []string{"db:native"})
	resourceOK(t, err)
	batch := codexFixture(t, `test "$1" = exec
printf '%s' `+codexShellLiteral(codexFixtureStart+codexFixtureComplete)+"\n")
	inv, err := batch.Invocation(harness.CodexRequest{Prompt: "synthetic batch", Timeout: 4 * time.Second})
	resourceOK(t, err)
	runner, err := NewRunner(f.resources)
	resourceOK(t, err)
	batchRun, err := runner.Execute(t.Context(), f.owner, run.ID, run.Revision, inv, nil)
	resourceOK(t, err)
	if batchRun.Completion.Result.Continuation.SessionID != codexFixtureThread {
		t.Fatalf("unverified batch result: %+v", batchRun)
	}

	log := filepath.Join(t.TempDir(), "launch")
	script := nativeCodexProbe + `
test "$#" -eq 5
test "$1" = resume
test "$2" = --no-daemon
test "$3" = --cd
test "$4" = "$(pwd -P)"
test "$4" = ` + codexShellLiteral(bundle.Worktree) + `
test "$5" = ` + codexShellLiteral(codexFixtureThread) + `
test "$TERM" = xterm-256color
test -t 0 && test -t 1 && test -t 2
test "$(stty size)" = "23 97"
printf 'launched\n' >> ` + codexShellLiteral(log) + `
printf 'READY\n'
IFS= read -r line
printf 'ack:%s\n' "$line" >&2
`
	c := serveNativeFixture(t, f, Config{nativeCodexPath: nativeFixturePath(t, script)})
	before, err := f.local.GetTask(f.owner, run.TaskID)
	resourceOK(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var content string
	result, err := nativeOpen(ctx, c, f.owner, run.TaskID, "", func(master *os.File, done <-chan struct{}) error {
		reader := bufio.NewReader(master)
		line, err := reader.ReadString('\n')
		if err != nil || strings.TrimSpace(line) != "READY" {
			return fmt.Errorf("synthetic terminal startup %q: %w", line, err)
		}
		last, err := c.NativeStatus(ctx, f.owner, run.TaskID)
		if err != nil || last.Last == nil || last.Last.State != tracking.NativeLaunchIntended ||
			!reflect.DeepEqual(last.Candidates, []tracking.RunID{run.ID}) ||
			last.CandidateDetails[run.ID] != (tracking.NativeCandidateDetails{
				Adapter: "codex", Phase: run.Phase, StartedAt: batchRun.IntendedAt,
			}) {
			return fmt.Errorf("active native handoff: %+v %v", last, err)
		}
		_, err = f.resources.Release(ctx, f.owner, run.ID)
		if !errors.Is(err, tracking.ErrNativeBusy) {
			t.Errorf("released active workspace: %v", err)
		}
		_, err = nativeOpen(ctx, c, f.owner, run.TaskID, "", noNativeInteraction)
		if !errors.Is(err, tracking.ErrNativeBusy) {
			t.Errorf("duplicate open: %v", err)
		}
		review := &tracking.NativeOpenReview{TaskRevision: before.Revision, LastAttempt: last.Last.AttemptID}
		_, err = c.OpenReviewedNativeSession(ctx, f.owner, run.TaskID, run.ID, "xterm-256color", 23, 97, noNativeInteraction, review)
		if !errors.Is(err, tracking.ErrNativeBusy) {
			t.Errorf("reviewed open with a held attempt: %v", err)
		}
		if _, err := io.WriteString(master, "human input\n"); err != nil {
			return err
		}
		<-done
		raw, err := io.ReadAll(reader)
		if err != nil && !errors.Is(err, unix.EIO) {
			return err
		}
		content = string(raw)
		return nil
	})
	resourceOK(t, err)
	if result.State != tracking.NativeExited || result.ExitCode == nil || *result.ExitCode != 0 ||
		result.RunID != run.ID || !strings.Contains(content, "ack:human input") {
		t.Fatalf("completion = %+v, terminal = %q", result, content)
	}
	data, err := os.ReadFile(log)
	resourceOK(t, err)
	if string(data) != "launched\n" {
		t.Fatalf("launch count changed: %s", data)
	}
	after, err := f.local.GetTask(f.owner, run.TaskID)
	resourceOK(t, err)
	if !reflect.DeepEqual(before, after) {
		t.Fatal("native exit changed task workflow")
	}
	saved, err := c.NativeStatus(ctx, f.owner, run.TaskID)
	resourceOK(t, err)
	if !reflect.DeepEqual(saved.Last, &result) {
		t.Fatalf("durable outcome = %+v", saved.Last)
	}
	_, err = f.resources.Release(ctx, f.owner, run.ID)
	resourceOK(t, err)
	t.Log("verified exact batch continuation, interactive input and stderr, duplicate exclusion, durable process outcome and separate cleanup")
}

func TestNativeDurableFences(t *testing.T) {
	f := newResourceFixture(t)
	first, second := f.run(t, "first"), f.run(t, "second")
	completedNativeFixture(t, f, first, "codex", nativeResult(strings.ToUpper(codexFixtureThread)))
	completedNativeFixture(t, f, second, "codex", nativeResult(codexFixtureThread))
	a, _, err := f.local.FindNativeTarget(f.owner, first.TaskID, "")
	resourceOK(t, err)
	b, _, err := f.local.FindNativeTarget(f.owner, second.TaskID, second.ID)
	resourceOK(t, err)
	if a.SessionID != b.SessionID {
		t.Fatal("UUID aliases bypass exclusivity")
	}
	opened, err := f.local.RecordNativeLaunch(a, "")
	resourceOK(t, err)
	_, err = f.local.RecordNativeLaunch(b, second.ID)
	resourceError(t, err, tracking.ErrNativeBusy)
	_, err = f.local.FinishNativeSession(opened, tracking.NativeStartFailed, nil)
	resourceOK(t, err)

	f.reopen(t)
	next, err := f.local.RecordNativeLaunch(b, "")
	resourceOK(t, err)
	_, err = f.local.FinishNativeSession(opened, tracking.NativeStartFailed, nil)
	resourceError(t, err, tracking.ErrConflict)
	f.reopen(t)
	status, err := f.local.GetNativeStatus(f.owner, second.TaskID)
	resourceOK(t, err)
	if status.Last == nil || !status.Last.Held() || status.Last.State != tracking.NativeLaunchIntended {
		t.Fatalf("lost launch reply became a stopped process after reopen: %+v", status.Last)
	}
	_, err = f.local.RecordNativeLaunch(a, first.ID)
	resourceError(t, err, tracking.ErrNativeBusy)
	_, err = f.resources.Release(t.Context(), f.owner, second.ID)
	resourceError(t, err, tracking.ErrNativeBusy)
	code := 0
	closed, err := f.local.FinishNativeSession(next, tracking.NativeUncertain, &code)
	resourceOK(t, err)
	if !closed.Held() {
		t.Fatal("uncertain completion released native ownership")
	}
	_, err = f.local.FinishNativeSession(next, tracking.NativeExited, &code)
	resourceError(t, err, tracking.ErrConflict)
}

func TestNativeSelection(t *testing.T) {
	f := newResourceFixture(t)
	first := f.run(t, "subject")
	completedNativeFixture(t, f, first, "codex", nativeResult(codexFixtureThread))
	task, err := f.local.GetTask(f.owner, first.TaskID)
	resourceOK(t, err)
	claim, err := f.local.Reservations(f.settings).Reserve(f.owner, task.ID, task.Revision)
	resourceOK(t, err)
	second, err := f.local.BindRun(f.owner, claim.ID, claim.Revision)
	resourceOK(t, err)
	completedNativeFixture(t, f, second, "claude", nativeResult(claudeFixtureSession))
	_, _, err = f.local.FindNativeTarget(f.owner, first.TaskID, "")
	resourceError(t, err, tracking.ErrNativeAmbiguous)
	status, err := f.local.GetNativeStatus(f.owner, first.TaskID)
	resourceOK(t, err)
	if len(status.Candidates) != 2 || !status.Valid() {
		t.Fatalf("ambiguous choices are not inspectable: %+v", status)
	}
	for _, id := range []tracking.RunID{first.ID, second.ID} {
		target, bundle, err := f.local.FindNativeTarget(f.owner, first.TaskID, id)
		resourceOK(t, err)
		if target.RunID != id || bundle.RunID != id {
			t.Fatalf("explicit selection picked a different run: %+v", target)
		}
	}

	for _, tc := range []struct {
		name, adapter, session string
		want                   error
	}{
		{"unsupported", "synthetic", codexFixtureThread, tracking.ErrNativeUnsupported},
		{"invalid", "claude", "native-session-name", tracking.ErrNativeInvalid},
		{"missing", "codex", "", tracking.ErrNativeMissing},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := f.run(t, tc.name)
			completedNativeFixture(t, f, r, tc.adapter, nativeResult(tc.session))
			_, _, err := f.local.FindNativeTarget(f.owner, r.TaskID, "")
			resourceError(t, err, tc.want)
			_, _, err = f.local.FindNativeTarget(f.owner, r.TaskID, first.ID)
			resourceError(t, err, tracking.ErrNativeMissing)
		})
	}
	_, err = f.resources.Release(t.Context(), f.owner, first.ID)
	resourceOK(t, err)
	_, _, err = f.local.FindNativeTarget(f.owner, first.TaskID, first.ID)
	resourceError(t, err, tracking.ErrNativeWorkspace)
}

func TestNativeCancelAndProviderExit(t *testing.T) {
	f := newResourceFixture(t)
	run := f.run(t, "provider failures")
	bundle := completedNativeFixture(t, f, run, "codex", nativeResult(codexFixtureThread))
	permission := filepath.Join(bundle.Worktree, "payload")
	code := nativeCodexProbe + `
printf 'ATTACHED\n'
IFS= read -r line
exit 23
`
	c := serveNativeFixture(t, f, Config{nativeCodexPath: nativeFixturePath(t, code)})
	ctx, cancel := context.WithCancel(t.Context())
	_, err := nativeOpen(ctx, c, f.owner, run.TaskID, run.ID, func(master *os.File, done <-chan struct{}) error {
		_, err := bufio.NewReader(master).ReadString('\n')
		cancel()
		<-done
		return err
	})
	resourceError(t, err, context.Canceled)
	resourceError(t, err, ErrNativeReply)
	waitNativeState(t, c, f.owner, run.TaskID, tracking.NativeExited)
	stopped, err := nativeOpen(t.Context(), c, f.owner, run.TaskID, run.ID, func(master *os.File, done <-chan struct{}) error {
		_, err := io.WriteString(master, "exit\n")
		<-done
		return err
	})
	resourceOK(t, err)
	if stopped.State != tracking.NativeExited || stopped.ExitCode == nil || *stopped.ExitCode != 23 {
		t.Fatalf("native provider status was lost: %+v", stopped)
	}
	resourceOK(t, os.Rename(permission, permission+".moved"))
	if _, err := nativeOpen(t.Context(), c, f.owner, run.TaskID, run.ID, func(master *os.File, done <-chan struct{}) error {
		_, err := io.WriteString(master, "exit\n")
		<-done
		return err
	}); err != nil {
		t.Fatalf("resume rejected an edited but still-owned workspace: %v", err)
	}
}

func waitNativeState(t *testing.T, c Client, owner project.ID, task tracking.TaskID, state tracking.NativeSessionState) {
	t.Helper()
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		status, err := c.NativeStatus(t.Context(), owner, task)
		resourceOK(t, err)
		if status.Last != nil && status.Last.State == state {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("native attempt did not reach %s", state)
}

// A provider can leave the original group occupied. This is process evidence
// for retention even though its own successful exit can already be reported.
func TestNativeWaitRetainsOccupiedGroup(t *testing.T) {
	cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c", "sleep 3 & exit 0")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	resourceOK(t, cmd.Start())
	state, code := waitNativeChild(cmd)
	if state != tracking.NativeUncertain || code == nil || *code != 0 {
		t.Fatalf("occupied process group declared stopped: %s %v", state, code)
	}
}

func TestNativeCancellationRetainsUnresolvedOwnership(t *testing.T) {
	f := newResourceFixture(t)
	run := f.run(t, "canceled native attachment")
	completedNativeFixture(t, f, run, "codex", nativeResult(codexFixtureThread))
	script := nativeCodexProbe + "trap '' HUP\nsleep 2 &\nprintf 'READY\\n'\nexec /bin/cat\n"
	c := serveNativeFixture(t, f, Config{nativeCodexPath: nativeFixturePath(t, script)})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	_, err := nativeOpen(ctx, c, f.owner, run.TaskID, run.ID, func(master *os.File, done <-chan struct{}) error {
		line, err := bufio.NewReader(master).ReadString('\n')
		resourceOK(t, err)
		if strings.TrimSpace(line) != "READY" {
			t.Fatalf("provider readiness = %q", line)
		}
		cancel()
		<-done
		return ctx.Err()
	})
	resourceError(t, err, context.Canceled)
	resourceError(t, err, ErrNativeReply)
	waitNativeState(t, c, f.owner, run.TaskID, tracking.NativeUncertain)
	_, err = f.resources.Release(t.Context(), f.owner, run.ID)
	resourceError(t, err, tracking.ErrNativeBusy)
}

func TestNativeOpenRestoredSource(t *testing.T) {
	f := newResourceFixture(t)
	run := f.run(t, "missing source registration")
	completedNativeFixture(t, f, run, "codex", nativeResult(codexFixtureThread))
	c := serveNativeFixture(t, f, Config{nativeCodexPath: nativeFixturePath(t, nativeCodexProbe+"exit 0\n")})
	source := filepath.Join(f.repo, ".git")
	resourceOK(t, os.Rename(source, source+".missing"))
	_, err := nativeOpen(t.Context(), c, f.owner, run.TaskID, run.ID, func(*os.File, <-chan struct{}) error {
		t.Error("unavailable source opened a terminal")
		return nil
	})
	resourceError(t, err, tracking.ErrNativeWorkspace)
	status, err := c.NativeStatus(t.Context(), f.owner, run.TaskID)
	resourceOK(t, err)
	if status.Last != nil {
		t.Fatalf("unavailable source recorded an attempt: %+v", status.Last)
	}
	resourceOK(t, os.Rename(source+".missing", source))
	receipt, err := nativeOpen(t.Context(), c, f.owner, run.TaskID, run.ID, noNativeInteraction)
	resourceOK(t, err)
	if receipt.State != tracking.NativeExited || receipt.ExitCode == nil || *receipt.ExitCode != 0 {
		t.Fatalf("restored source returned %+v", receipt)
	}
}

func TestNativeTaskConcurrentLaunch(t *testing.T) {
	f := newResourceFixture(t)
	run := f.run(t, "simultaneous launch")
	completedNativeFixture(t, f, run, "codex", nativeResult(codexFixtureThread))
	target, _, err := f.local.FindNativeTarget(f.owner, run.TaskID, run.ID)
	resourceOK(t, err)
	var wg sync.WaitGroup
	open := make(chan struct{})
	errs := make(chan error, 2)
	for range 2 {
		wg.Go(func() {
			<-open
			_, err := f.local.RecordNativeLaunch(target, run.ID)
			errs <- err
		})
	}
	close(open)
	wg.Wait()
	first, second := <-errs, <-errs
	if first != nil {
		first, second = second, first
	}
	if first != nil || !(errors.Is(second, tracking.ErrNativeBusy) || errors.Is(second, tracking.ErrConflict)) {
		t.Fatalf("two competing grants = %v, %v", first, second)
	}
}

func TestNativeOpenRefusals(t *testing.T) {
	for _, scenario := range []string{"missing", "malformed", "pty allocation", "pty sizing", "wrong workspace", "start failed", "claude", "provider unavailable", "provider incompatible"} {
		t.Run(scenario, func(t *testing.T) {
			f := newResourceFixture(t)
			run := f.run(t, scenario)
			var bundle OwnedResources
			var want error
			adapter := "codex"
			id := codexFixtureThread
			cfg := Config{nativeCodexPath: nativeFixturePath(t, nativeCodexProbe+"exit 0\n")}
			if scenario == "claude" {
				adapter, id = "claude", claudeFixtureSession
				cfg.nativeClaudePath = nativeFixturePath(t, `#!/bin/sh
set -eu
case "$*" in
--version) echo '2.1.337 (Claude Code)'; exit ;;
--help) printf '%s\n' '  -r, --resume [value] Resume by session ID' '  --permission-mode <mode> (choices: "manual")'; exit ;;
esac
test "$*" = '--resume `+claudeFixtureSession+` --permission-mode manual'
test "$CLAUDE_CODE_DISABLE_AGENT_VIEW" = 1
test "$CLAUDE_CODE_DISABLE_BACKGROUND_TASKS" = 1
printf 'CLAUDE\n'
`)
			}
			if scenario != "missing" {
				bundle = completedNativeFixture(t, f, run, adapter, nativeResult(id))
			}
			switch scenario {
			case "missing":
				want = tracking.ErrNativeMissing
			case "malformed":
				want = ErrInvalidRequest
			case "pty allocation":
				cfg.nativePTY = func() (*os.File, *os.File, error) { return nil, nil, unix.EMFILE }
				want = ErrNativeTerminal
			case "pty sizing":
				cfg.nativePTY = func() (*os.File, *os.File, error) {
					read, write, err := os.Pipe()
					return read, write, err
				}
				want = ErrNativeTerminal
			case "wrong workspace":
				resourceOK(t, os.Rename(bundle.Worktree, bundle.Worktree+"-original"))
				resourceOK(t, os.Mkdir(bundle.Worktree, 0700))
				want = tracking.ErrNativeWorkspace
			case "start failed":
				// Probes succeed before an executable replacement becomes
				// visible to Start. No interactive process can run afterward.
				cfg.nativeCodexPath = nativeFixturePath(t, `#!/bin/sh
set -eu
case "$*" in
--version) printf 'codex-cli 0.174.0\n'; exit ;;
"resume --help")
    printf 'Usage: codex resume [OPTIONS] [SESSION_ID] [PROMPT]\n  --cd <DIR> Working root\n  --no-daemon Run embedded\n'
    rm -- "$0"
    exit ;;
esac
exit 99
`)
			case "provider unavailable":
				cfg.nativeCodexPath = filepath.Join(t.TempDir(), "missing fixture")
				want = harness.ErrNativeUnavailable
			case "provider incompatible":
				cfg.nativeCodexPath = nativeFixturePath(t, "#!/bin/sh\necho invalid\n")
				want = harness.ErrNativeIncompatible
			}
			client := serveNativeFixture(t, f, cfg)
			if scenario == "malformed" {
				conn, err := client.dialTracking(t.Context())
				resourceOK(t, err)
				defer conn.Close()
				_, err = io.WriteString(conn, "{\"version\":1,\"method\":\"session.open\",\"params\":{\"terminal\":null}}\n")
				resourceOK(t, err)
				terminal, err := readNativeControl(conn)
				resourceOK(t, err)
				if terminal != nil {
					t.Fatal("malformed request received a PTY")
				}
				_, err = readTrackingResult(t.Context(), bufio.NewReader(conn), sessionOpen, tracking.NativeSession.Valid, true)
				resourceError(t, err, want)
				return
			}
			got, err := nativeOpen(t.Context(), client, f.owner, run.TaskID, run.ID, func(master *os.File, done <-chan struct{}) error {
				if scenario != "claude" {
					t.Errorf("unexpected terminal for %s", scenario)
				} else {
					<-done
					line, err := bufio.NewReader(master).ReadString('\n')
					if err != nil || strings.TrimSpace(line) != "CLAUDE" {
						t.Errorf("Claude terminal output %q %v", line, err)
					}
				}
				return nil
			})
			if want != nil {
				resourceError(t, err, want)
			} else {
				resourceOK(t, err)
				wantState := tracking.NativeStartFailed
				if scenario == "claude" {
					wantState = tracking.NativeExited
				}
				if got.State != wantState {
					t.Fatalf("state = %q, want %q", got.State, wantState)
				}
			}
			status, err := client.NativeStatus(t.Context(), f.owner, run.TaskID)
			resourceOK(t, err)
			if want != nil && status.Last != nil || want == nil && (status.Last == nil || status.Last.Held()) {
				t.Fatalf("provider status carried the wrong hold: %+v", status.Last)
			}
		})
	}
}

func TestNativeWireMisdelivery(t *testing.T) {
	f := newResourceFixture(t)
	run := f.run(t, "native wire subject")
	for _, scenario := range []string{"lost", "wrong marker", "extra descriptors", "missing descriptor", "truncated rights", "protocol body", "terminal failure"} {
		t.Run(scenario, func(t *testing.T) {
			dir, err := os.MkdirTemp("/tmp", "shipit-anc-")
			resourceOK(t, err)
			t.Cleanup(func() { resourceOK(t, os.RemoveAll(dir)) })
			dir, err = filepath.EvalSymlinks(dir)
			resourceOK(t, err)
			path, err := socketPath(dir)
			resourceOK(t, err)
			listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
			resourceOK(t, err)
			defer listener.Close()
			resourceOK(t, os.Chmod(path, 0600))
			master, slave, err := pty.Open()
			resourceOK(t, err)
			defer master.Close()
			defer slave.Close()
			peerDone := make(chan error, 1)
			go func() {
				conn, err := listener.AcceptUnix()
				if err != nil {
					peerDone <- err
					return
				}
				defer conn.Close()
				_, err = readFrame(conn)
				if err == nil {
					switch scenario {
					case "wrong marker":
						_, _, err = conn.WriteMsgUnix([]byte{'X'}, unix.UnixRights(int(master.Fd())), nil)
					case "extra descriptors":
						_, _, err = conn.WriteMsgUnix([]byte{sessionTerminal}, unix.UnixRights(int(master.Fd()), int(master.Fd())), nil)
					case "missing descriptor":
						_, err = conn.Write([]byte{sessionTerminal})
					case "truncated rights":
						rights := make([]int, 32)
						for i := range rights {
							rights[i] = int(master.Fd())
						}
						_, _, err = conn.WriteMsgUnix([]byte{sessionTerminal}, unix.UnixRights(rights...), nil)
					case "protocol body":
						_, err = io.WriteString(conn, "R{\"version\":1,\"result\":{\"state\":\"exited\"}}\n")
					case "terminal failure":
						_, _, err = conn.WriteMsgUnix([]byte{sessionTerminal}, unix.UnixRights(int(master.Fd())), nil)
					}
				}
				peerDone <- err
			}()
			client := Client{RuntimeDir: dir}
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			_, err = nativeOpen(ctx, client, f.owner, run.TaskID, run.ID, func(*os.File, <-chan struct{}) error {
				if scenario != "terminal failure" {
					t.Errorf("malformed wire reached attach")
				}
				return unix.EIO
			})
			resourceError(t, err, ErrNativeReply)
			resourceOK(t, <-peerDone)
		})
	}
}

func TestNativeClientInputAndMissingDaemon(t *testing.T) {
	client := Client{RuntimeDir: filepath.Join(t.TempDir(), "missing")}
	owner, task := project.ID(strings.Repeat("a", 64)), tracking.TaskID(strings.Repeat("b", 32))
	_, err := client.NativeStatus(t.Context(), "invalid owner", task)
	resourceError(t, err, tracking.ErrInvalid)
	_, err = nativeOpen(t.Context(), client, owner, task, "", nil)
	resourceError(t, err, tracking.ErrInvalid)
	_, err = nativeOpen(t.Context(), client, owner, task, "", noNativeInteraction)
	resourceError(t, err, ErrUnavailable)
	review := &tracking.NativeOpenReview{TaskRevision: 1, LastAttempt: "invalid/attempt"}
	_, err = client.OpenReviewedNativeSession(t.Context(), owner, task, "exact", "xterm", 24, 80, noNativeInteraction, review)
	resourceError(t, err, tracking.ErrInvalid)
	review.LastAttempt = ""
	_, err = client.OpenReviewedNativeSession(t.Context(), owner, task, "", "xterm", 24, 80, noNativeInteraction, review)
	resourceError(t, err, tracking.ErrInvalid)
	state, code := waitNativeChild(exec.Command("/bin/sh"))
	if state != tracking.NativeUncertain || code != nil {
		t.Fatalf("missing wait status became proof: %s %v", state, code)
	}
}

func TestNativeClientAdmissionLimit(t *testing.T) {
	f := newResourceFixture(t)
	var runs []tracking.Run
	for n := 0; n <= maxNativeClients; n++ {
		run := f.run(t, fmt.Sprint(n))
		completedNativeFixture(t, f, run, "codex", nativeResult(fmt.Sprintf("0199a213-81c0-7800-8aa1-%012d", n)))
		runs = append(runs, run)
	}
	c := serveNativeFixture(t, f, Config{nativeCodexPath: nativeFixturePath(t, nativeCodexProbe+"IFS= read -r line\n")})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	results := make(chan error, maxNativeClients)
	started := make(chan struct{}, maxNativeClients)
	for _, run := range runs[:maxNativeClients] {
		go func() {
			_, err := nativeOpen(ctx, c, f.owner, run.TaskID, "", func(master *os.File, done <-chan struct{}) error {
				started <- struct{}{}
				<-done
				return nil
			})
			results <- err
		}()
	}
	for range maxNativeClients {
		select {
		case <-started:
		case <-ctx.Done():
			t.Fatal("native terminal admission did not reach its limit")
		}
	}
	refused := runs[maxNativeClients]
	_, err := nativeOpen(ctx, c, f.owner, refused.TaskID, "", noNativeInteraction)
	resourceError(t, err, ErrNativeClients)
	_, err = c.NativeStatus(ctx, f.owner, refused.TaskID)
	resourceOK(t, err)
	cancel()
	for range maxNativeClients {
		resourceError(t, <-results, context.Canceled)
	}
}

func TestNativeLostTerminalTransferStillWaits(t *testing.T) {
	f := newResourceFixture(t)
	run := f.run(t, "lost terminal transfer")
	completedNativeFixture(t, f, run, "codex", nativeResult(codexFixtureThread))
	dir, err := os.MkdirTemp("/tmp", "shipit-terminal-link-")
	resourceOK(t, err)
	t.Cleanup(func() { resourceOK(t, os.RemoveAll(dir)) })
	path := filepath.Join(dir, "session.sock")
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	resourceOK(t, err)
	defer listener.Close()
	peer, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: path, Net: "unix"})
	resourceOK(t, err)
	defer peer.Close()
	server, err := listener.AcceptUnix()
	resourceOK(t, err)
	defer server.Close()
	_ = peer.SetDeadline(time.Now().Add(5 * time.Second))
	params := nativeSessionRequest{taskScope{projectScope{f.owner}, run.TaskID}, run.ID, "xterm", 24, 80, nil}
	message, err := json.Marshal(params)
	resourceOK(t, err)
	cfg := Config{
		nativeCodexPath: nativeFixturePath(t, nativeCodexProbe+"IFS= read -r line\n"),
		nativePTY: func() (*os.File, *os.File, error) {
			// The provider retains ordinary read/write semantics. Only
			// the server-side transport of the master descriptor fails.
			if err := server.SetWriteDeadline(time.Now().Add(-time.Second)); err != nil {
				return nil, nil, err
			}
			return pty.Open()
		},
	}
	serveNativeOpen(t.Context(), server, bufio.NewReader(server), f.resources, cfg, make(chan struct{}, 1),
		request{Version: protocolVersion, Method: sessionOpen, Params: message})
	found, err := f.local.GetNativeStatus(f.owner, run.TaskID)
	resourceOK(t, err)
	if found.Last == nil || found.Last.State != tracking.NativeExited {
		t.Fatalf("failed master handoff did not retain and record Wait evidence: %+v", found.Last)
	}
	_, err = readNativeControl(peer)
	resourceError(t, err, ErrProtocol)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = requestNativeControl(ctx, peer, params)
	resourceError(t, nativeReplyError(ctx, err), context.Canceled)
	if errors.Is(nativeReplyError(ctx, err), ErrNativeReply) {
		t.Fatal("cancellation before sending carried an uncertain result")
	}
	resourceOK(t, peer.Close())
	_, err = requestNativeControl(t.Context(), peer, params)
	resourceError(t, nativeReplyError(t.Context(), err), ErrUnavailable)
	if errors.Is(err, ErrUncertainWrite) {
		t.Fatal("closed sender dispatched an incomplete request")
	}
	params.Terminal = strings.Repeat("x", maxTrackingRequest)
	_, err = requestNativeControl(t.Context(), peer, params)
	resourceError(t, err, ErrRequestTooLarge)
}

func TestNativeChildRechecksOwnershipBeforeStart(t *testing.T) {
	f := newResourceFixture(t)
	run := f.run(t, "held after filesystem selection")
	completedNativeFixture(t, f, run, "codex", nativeResult(codexFixtureThread))
	target, bundle, err := f.local.FindNativeTarget(f.owner, run.TaskID, run.ID)
	resourceOK(t, err)
	_, err = f.local.RecordNativeLaunch(target, run.ID)
	resourceOK(t, err)
	cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c", "exit 13")
	cmd.Dir = describeResources(bundle).Worktree
	master, slave, err := pty.Open()
	resourceOK(t, err)
	defer master.Close()
	defer slave.Close()
	_, startErr, err := f.resources.startNativeChild(t.Context(), target, bundle, run.ID, cmd, slave, nil)
	if startErr != nil || cmd.Process != nil {
		t.Fatal("the provider started without the new launch grant")
	}
	resourceError(t, err, tracking.ErrNativeBusy)
}
