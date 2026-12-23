package main

import (
	"bytes"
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
	"syscall"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/conversations"
	"github.com/contribyard/shipit/internal/daemon"
	"github.com/contribyard/shipit/internal/overview"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/sessionhost"
	"github.com/contribyard/shipit/internal/tracking"
	"github.com/creack/pty"
	"golang.org/x/term"
)

func TestProjectSessionsCLISmoke(t *testing.T) {
	f := newCLIFixture(t)
	repo, linked := prepareOnboardingRepo(t, f)
	f.checkout = repo
	owner, err := project.Discover(t.Context(), repo)
	sessionOK(t, err)
	root, err := filepath.EvalSymlinks(repo)
	sessionOK(t, err)
	linkedRoot, err := filepath.EvalSymlinks(linked)
	sessionOK(t, err)
	stop := f.startDaemon(t, "daemon")
	defer stop(syscall.SIGTERM)
	cliHarness := strings.Replace(conversationHarness, "read line\nexit 0", `if [ -n "${SHIPIT_FIXTURE_EXIT_CODE-}" ]; then exit "$SHIPIT_FIXTURE_EXIT_CODE"; fi
read line
exit 0`, 1)
	bin := dispatchPath(t, f, "project-session-harnesses", map[string]string{"claude": cliHarness, "codex": cliHarness})
	tmux, err := exec.LookPath("tmux")
	sessionOK(t, err)

	command := func(dir, termName string, args ...string) *exec.Cmd {
		t.Helper()
		cmd := f.command(t, args...)
		cmd.Dir = dir
		cmd.Env = append(cmd.Env, "PATH="+bin, "TERM="+termName)
		return cmd
	}
	refusal := func(dir string, code int, name string, args ...string) cliResult {
		t.Helper()
		got := runCommand(t, command(dir, "", append([]string{"--json", "session", "start"}, args...)...))
		jsonError(t, got, code, name)
		if strings.Contains(got.errOut, "Harness ") || got.out != "" {
			t.Fatalf("refusal printed a preamble or a result: %+v", got)
		}
		return got
	}

	refusal(f.root, 1, "project_discovery", "--prompt", "Check fixture")
	refusal(repo, 4, "dispatch_worktree", "--prompt", "Check fixture")
	successJSON[initResult](t, f, append([]string{"init", "--no-service", "--name", "Project sessions fixture", "--global-role", "qa=codex"}, prepareOnboardingSkills(t, f)...)...)
	execution := successJSON[tracking.ExecutionControl](t, f, "project", "execution", "get")
	scope := []string{"--project-id", string(owner.ID)}
	task := successJSON[tracking.Task](t, f, append([]string{"task", "create", "--title", "Separate fixture card"}, scope...)...)
	skillPath := filepath.Join(repo, "fixture", "review_code", "SKILL.md")
	sessionOK(t, os.MkdirAll(filepath.Dir(skillPath), 0700))
	writeOnboardingFile(t, skillPath, "---\nname: review_code\ndescription: Inspect this fixture.\n---\nExact review_code instructions.\n")
	writeOnboardingFile(t, filepath.Join(repo, "shipit.flow.json"), `{"phases":[{"name":"backlog","skills":{"review_code":"fixture/review_code/SKILL.md"}},{"name":"qa","skills":{"review_code":"fixture/review_code/SKILL.md"}}],"done":"qa"}`)
	view := successJSON[observedFlow](t, f, "flow", "show")
	if got := refusal(repo, 4, "dispatch_skill", "--skill", "review_code", "--phase", "qa"); !strings.Contains(got.errOut, "flow accept") {
		t.Fatalf("untrusted skill: %+v", got)
	}
	refusal(repo, 4, "dispatch_skill", "--skill", "review_code")
	refusal(repo, 4, "dispatch_skill", "--skill", "unknown")
	refusal(repo, 4, "dispatch_skill", "--skill", "review_code", "--phase", "tad")
	successJSON[observedFlow](t, f, "flow", "accept", "--digest", view.Repository.Digest)
	if got := refusal(repo, 4, "dispatch_skill", "--skill", "review_code"); !strings.Contains(got.errOut, "Specify --phase") {
		t.Fatalf("ambiguous skill: %+v", got)
	}
	proxy, listener := f.withPeer(t, "lost-flow")
	await := servePeer(t, listener,
		func(conn *net.UnixConn, req requestFrame) error {
			if req.Method != "project.repository.get" {
				return fmt.Errorf("expected repository lookup, received %s", req.Method)
			}
			frame, err := forwardFrame(f.run, req)
			if err != nil {
				return err
			}
			return replyFrame(conn, frame)
		},
		func(_ *net.UnixConn, req requestFrame) error {
			if req.Method != "flow.show" {
				return fmt.Errorf("expected flow lookup, received %s", req.Method)
			}
			return nil // Simulate the project connection dropping mid-command.
		})
	lostFlow := proxy.command(t, "--json", "session", "start", "--skill", "review_code", "--phase", "qa")
	lostFlow.Env = append(lostFlow.Env, "PATH="+bin)
	jsonError(t, runCommand(t, lostFlow), 3, "unavailable")
	await()

	proxy, listener = f.withPeer(t, "lost-skill-recheck")
	forward := func(method string) func(*net.UnixConn, requestFrame) error {
		return func(conn *net.UnixConn, req requestFrame) error {
			if req.Method != method {
				return fmt.Errorf("expected %s, received %s", method, req.Method)
			}
			frame, err := forwardFrame(f.run, req)
			if err != nil {
				return err
			}
			return replyFrame(conn, frame)
		}
	}
	await = servePeer(t, listener, forward("project.repository.get"), forward("flow.show"), forward("project.repository.get"),
		func(_ *net.UnixConn, req requestFrame) error {
			if req.Method != "flow.show" {
				return fmt.Errorf("expected final flow recheck, received %s", req.Method)
			}
			return nil
		})
	lostRecheck := proxy.command(t, "--json", "session", "start", "--skill", "review_code", "--phase", "qa")
	lostRecheck.Env = append(lostRecheck.Env, "PATH="+bin)
	jsonError(t, runCommand(t, lostRecheck), 3, "unavailable")
	await()

	proxy, listener = f.withPeer(t, "lost-prompt-repository")
	await = servePeer(t, listener,
		func(conn *net.UnixConn, req requestFrame) error {
			if req.Method != "project.repository.get" {
				return fmt.Errorf("expected repository lookup, received %s", req.Method)
			}
			frame, err := forwardFrame(f.run, req)
			if err != nil {
				return err
			}
			return replyFrame(conn, frame)
		},
		func(_ *net.UnixConn, req requestFrame) error {
			if req.Method != "project.repository.get" {
				return fmt.Errorf("expected repository recheck, received %s", req.Method)
			}
			return nil
		})
	lostRepository := proxy.command(t, "--json", "session", "start", "--prompt", "Read this fixture.")
	lostRepository.Env = append(lostRepository.Env, "PATH="+bin)
	jsonError(t, runCommand(t, lostRepository), 3, "unavailable")
	await()
	for _, name := range []string{"claude.log", "codex.log"} {
		assertOnboardingAbsent(t, filepath.Join(bin, name))
	}
	successJSON[launchResult](t, f, "project", "launch", "set", "--harness", "codex", "--model", "default-model")
	successJSON[launchResult](t, f, "project", "launch", "set", "--harness", "codex", "--phase", "qa", "--model", "qa-model")
	missing := filepath.Join(f.root, "missing")
	successJSON[launchResult](t, f, "project", "launch", "set", "--harness", "claude", "--add-dir", missing)
	refusal(repo, 4, "launch_directory", "--prompt", "Check fixture")
	successJSON[launchResult](t, f, "project", "launch", "unset", "--harness", "claude", "--field", "add-dirs")
	sessionOK(t, os.Rename(filepath.Join(bin, "claude"), filepath.Join(bin, "claude-hidden")))
	refusal(repo, 1, "dispatch_cli", "--prompt", "Check fixture")
	sessionOK(t, os.Rename(filepath.Join(bin, "claude-hidden"), filepath.Join(bin, "claude")))
	refusal(repo, 4, "dispatch_terminal", "--prompt", "Check fixture")
	withoutTTY := command(repo, "xterm-256color", "--json", "session", "start", "--prompt", "Check fixture")
	withoutTTY.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	jsonError(t, runCommand(t, withoutTTY), 4, "dispatch_terminal")

	brief := "Shipit session in project " + string(owner.ID) + ". This session has no card."
	foreground := command(linked, "xterm-256color", "--json", "session", "start", "--skill", "review_code", "--phase", "qa")
	foreground.Env = append(foreground.Env, "SHIPIT_FIXTURE_EXIT_CODE=0")
	receipt, preamble := projectSessionResult(t, runProjectSessionPTY(t, foreground, "FIXTURE HARNESS codex on a terminal", nil))
	if receipt.Status != "exited" || receipt.Harness != "codex" || receipt.ProjectID != owner.ID || receipt.SessionID != "foreground-1" ||
		!strings.Contains(preamble, "Harness Codex · profile qa-model · directory "+`"`+linkedRoot+`"`) {
		t.Fatalf("foreground result %+v, preamble %q", receipt, preamble)
	}
	log, err := os.ReadFile(filepath.Join(bin, "codex.log"))
	sessionOK(t, err)
	if !strings.HasPrefix(string(log), linkedRoot+"\n") || !strings.Contains(string(log), "-m\nqa-model\n") ||
		!strings.Contains(string(log), "Exact review_code instructions.") || !strings.Contains(string(log), brief) {
		t.Fatalf("inline skill argv %q", log)
	}
	failed := command(repo, "xterm-256color", "--json", "session", "start", "--prompt", "Read this fixture.")
	failed.Env = append(failed.Env, "SHIPIT_FIXTURE_EXIT_CODE=3")
	got := runProjectSessionPTY(t, failed, "FIXTURE HARNESS claude on a terminal", nil)
	preamble, problem, hasPreamble := strings.Cut(got.errOut, "\n")
	if !hasPreamble || !strings.Contains(preamble, "Harness Claude · profile harness default") || !strings.Contains(problem, "exited with status 3") {
		t.Fatalf("foreground exit result: %+v", got)
	}
	jsonError(t, cliResult{code: got.code, out: got.out, errOut: problem}, 1, "dispatch_exit")
	human := command(repo, "xterm-256color", "session", "start", "--prompt", "Read this fixture.", "--harness", "codex")
	human.Env = append(human.Env, "SHIPIT_FIXTURE_EXIT_CODE=0")
	if got := runProjectSessionPTY(t, human, "FIXTURE HARNESS codex on a terminal", nil); got.code != 0 || got.out != "" ||
		!strings.Contains(got.errOut, "Harness Codex · profile default-model") {
		t.Fatalf("custom prompt used the phase-specific profile or wrote a human receipt: %+v", got)
	}
	before, err := os.ReadFile(filepath.Join(bin, "claude.log"))
	sessionOK(t, err)
	noProfile := command(repo, "xterm-256color", "--json", "session", "start", "--prompt", "This prompt must not launch.")
	runProjectSessionWithBrokenStderr(t, noProfile)
	afterFailedPreamble, err := os.ReadFile(filepath.Join(bin, "claude.log"))
	sessionOK(t, err)
	if !bytes.Equal(before, afterFailedPreamble) {
		t.Fatal("the harness launched after the profile could not be printed")
	}

	sync := f.command(t, syncSkillArgs(t, f)...)
	if got := runCommand(t, sync); got.code != 0 {
		t.Fatalf("sync accepted skill: %+v", got)
	}
	sessionOK(t, os.Symlink(tmux, filepath.Join(bin, "tmux")))
	socket := filepath.Join(f.run, "tmux.sock")
	t.Cleanup(func() { _ = exec.Command(tmux, "-S", socket, "kill-server").Run() })

	const id = "11111111-1111-4111-8111-111111111111"
	now := time.Now()
	storeFile(t, filepath.Join(f.root, "stores", "claude", "projects", claudeSlug(root), id+".jsonl"),
		storeLine(t, map[string]any{"type": "user", "cwd": root, "timestamp": now.UTC().Format(time.RFC3339Nano),
			"message": map[string]any{"role": "user", "content": brief + "\n\nA previous project conversation."}}), now)

	expect, send, _, wait := runOverviewTTY(t, command(repo, "xterm-256color"))
	expect("Separate fixture card")
	send("S")
	expect("Choose a phase skill")
	send("s")
	expect("backlog / review_code")
	expect("qa / review_code")
	send("\x1b[B")
	send("\r")
	expect("Run review_code in Codex")
	expect("qa-model")
	send("\r")
	expect("FIXTURE HARNESS codex on a terminal")
	expect("Project sessions fixture · review_code · Shift+← returns to Shipit")
	log, err = os.ReadFile(filepath.Join(bin, "codex.log"))
	sessionOK(t, err)
	if !strings.Contains(string(log), "$review_code "+brief) {
		t.Fatalf("installed skill argv %q", log)
	}
	detach := func() {
		t.Helper()
		time.Sleep(500 * time.Millisecond)
		send("\x1b[1;2D")
	}
	detach()
	expect("Codex is still running")
	send("\x1b")
	expect("sessions ●1")
	send("\r")
	expect("Separate fixture card")
	expect("Summary")
	send("\x1b")
	expect("sessions ●1")
	send("S")
	expect("Return to Codex")
	send("r")
	expect("Shift+← returns to Shipit")
	detach()
	expect("Codex is still running")
	send("x")
	expect("End Codex session")
	send("y")
	expect("session ended")
	expect("No running project sessions.")
	send("v")
	expect(id)
	send("\r")
	expect("Resume Claude conversation")
	send("\r")
	expect("FIXTURE HARNESS claude on a terminal")
	if got, err := os.ReadFile(filepath.Join(bin, "claude.log")); err != nil || !strings.Contains(string(got), "--resume\n"+id) {
		t.Fatalf("project conversation resume argv %q: %v", got, err)
	}
	send("done\r")
	expect("Claude session ended")
	send("q")
	wait(0)
	after := successJSON[tracking.Task](t, f, append([]string{"task", "get", "--task-id", string(task.ID)}, scope...)...)
	if !reflect.DeepEqual(task, after) {
		t.Fatalf("project sessions changed the card: before %+v after %+v", task, after)
	}
	entries := successJSON[tracking.Page[tracking.Task]](t, f, append([]string{"task", "list"}, scope...)...)
	if len(entries.Items) != 1 {
		t.Fatalf("project sessions changed card count: %+v", entries)
	}

	background := command(repo, "xterm-256color", "--json", "session", "start", "--prompt", "Read this fixture.", "--harness", "claude")
	receipt, preamble = projectSessionResult(t, runProjectSessionPTY(t, background, "FIXTURE HARNESS claude on a terminal", func() {
		// The overview journey has already exercised the detach chord.
		// Detach this exact fixture client's session to verify the CLI receipt.
		deadline := time.Now().Add(3 * time.Second)
		for {
			attached, err := exec.Command(tmux, "-S", socket, "display-message", "-p", "-t", "shipit-session-claude-1", "#{session_attached}").Output()
			if err == nil && strings.TrimSpace(string(attached)) == "1" {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("CLI tmux client was not attached: %q, %v", attached, err)
			}
			time.Sleep(20 * time.Millisecond)
		}
		sessionOK(t, exec.Command(tmux, "-S", socket, "detach-client", "-s", "shipit-session-claude-1").Run())
	}))
	if receipt.Status != "detached" || receipt.SessionID != "shipit-session-claude-1" ||
		receipt.ProjectID != owner.ID || receipt.Harness != "claude" || !strings.Contains(preamble, "profile harness default") {
		t.Fatalf("detached CLI result %+v, preamble %q", receipt, preamble)
	}
	log, err = os.ReadFile(filepath.Join(bin, "claude.log"))
	sessionOK(t, err)
	if !strings.Contains(string(log), brief+"\n\nRead this fixture.\n") {
		t.Fatalf("custom prompt argv %q", log)
	}
	commandOutput, err := exec.Command(tmux, "-S", socket, "list-sessions", "-F", "#{session_name}|#{@shipit-task}|#{@shipit-kind}").Output()
	sessionOK(t, err)
	if string(commandOutput) != receipt.SessionID+"||custom\n" {
		t.Fatalf("detached session labels %q", commandOutput)
	}
	if after := successJSON[tracking.ExecutionControl](t, f, "project", "execution", "get"); after != execution {
		t.Fatalf("project sessions changed execution control: before %+v after %+v", execution, after)
	}
	writeOnboardingFile(t, skillPath, "---\nname: review_code\ndescription: Revised fixture.\n---\nChanged review_code instructions.\n")
	if got := refusal(repo, 4, "dispatch_skill", "--skill", "review_code", "--phase", "qa"); !strings.Contains(got.errOut, "Cannot load the current phase skill") {
		t.Fatalf("changed accepted skill: %+v", got)
	}
}

func TestProjectPromptRejectsOutsideRepositoryAndUnavailableDaemon(t *testing.T) {
	f := newCLIFixture(t)
	repo, _ := prepareOnboardingRepo(t, f)
	f.checkout = repo
	t.Run("unavailable daemon", func(t *testing.T) {
		jsonError(t, f.call(t, "--json", "session", "start", "--prompt", "Read the fixture"), 3, "unavailable")
	})
	t.Run("outside the repository", func(t *testing.T) {
		outside := f
		outside.checkout = f.root
		got := outside.call(t, "--json", "session", "start", "--prompt", "Read the fixture")
		jsonError(t, got, 1, "project_discovery")
		if !strings.Contains(got.errOut, "Run this command from a registered project's Git worktree.") {
			t.Fatalf("outside discovery gives no usable guidance: %s", got.errOut)
		}
	})
}

func TestProjectPromptPreservesCanceledDiscovery(t *testing.T) {
	f := cliFixture{root: shortTempDir(t)}
	repo, _ := prepareOnboardingRepo(t, f)
	t.Chdir(repo)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	opts := globalOptions{configDir: t.TempDir(), dataDir: t.TempDir(), runtimeDir: shortTempDir(t)}
	_, err := sessionStartCommand(ctx, opts, []string{"--prompt", "Read this fixture."})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled project discovery returned %v", err)
	}
}

func TestProjectPromptPreservesCancellationDuringDaemonLookup(t *testing.T) {
	f := cliFixture{root: shortTempDir(t)}
	repo, _ := prepareOnboardingRepo(t, f)
	t.Chdir(repo)
	proxy, listener := f.withPeer(t, "canceled-repository")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	await := servePeer(t, listener, func(_ *net.UnixConn, req requestFrame) error {
		if req.Method != "project.repository.get" {
			return fmt.Errorf("expected repository lookup, received %s", req.Method)
		}
		cancel()
		return nil
	})
	opts := globalOptions{configDir: t.TempDir(), dataDir: t.TempDir(), runtimeDir: proxy.run}
	_, err := sessionStartCommand(ctx, opts, []string{"--prompt", "Read this fixture."})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled daemon lookup returned %v", err)
	}
	await()
}

func TestProjectConversationReopenRequiresRegisteredRepository(t *testing.T) {
	f := newCLIFixture(t)
	repo, _ := prepareOnboardingRepo(t, f)
	owner, err := project.Discover(t.Context(), repo)
	sessionOK(t, err)
	stop := f.startDaemon(t, "daemon")
	defer stop(syscall.SIGTERM)

	bin := dispatchPath(t, f, "reopen-harnesses", map[string]string{"claude": "#!/bin/sh\nexit 0\n"})
	t.Setenv("PATH", bin)
	host := &recordingHost{}
	session := overviewSession{client: daemon.Client{RuntimeDir: f.run}, codex: &codexKeys{}}
	request := overview.Reopen{ProjectID: owner.ID, Conversation: conversations.Conversation{
		Harness: "claude", ID: "11111111-1111-4111-8111-111111111111", Dir: repo,
	}}
	started, ending, err := session.reopenConversation(t.Context(), host, request)
	var known problem
	if started.ID != "" || ending != sessionhost.Exited || len(host.specs) != 0 ||
		!errors.As(err, &known) || known.Code != "reopen_worktree" {
		t.Fatalf("unregistered project reopen returned %+v, %v, %v and started %d sessions", started, ending, err, len(host.specs))
	}
}

func runProjectSessionWithBrokenStderr(t *testing.T, cmd *exec.Cmd) {
	t.Helper()
	master, slave, err := pty.Open()
	sessionOK(t, err)
	defer func() { _ = master.Close(); _ = slave.Close() }()
	sessionOK(t, pty.Setsize(slave, &pty.Winsize{Rows: 30, Cols: 120}))
	input, broken, err := os.Pipe()
	sessionOK(t, err)
	sessionOK(t, input.Close())
	defer func() { _ = broken.Close() }()
	cmd.Stdin, cmd.Stderr = slave, broken
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
	out, err := cmd.Output()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 || len(out) != 0 {
		t.Fatalf("launch with unwritable profile output: stdout %q, exit %v", out, err)
	}
}

func projectSessionResult(t *testing.T, got cliResult) (projectSessionReceipt, string) {
	t.Helper()
	var result projectSessionReceipt
	if got.code != 0 || json.Unmarshal([]byte(got.out), &result) != nil {
		t.Fatalf("invalid project session result: %+v", got)
	}
	return result, got.errOut
}

// The PTY remains the controlling terminal when stdout and stderr are
// captured independently. Only the result belongs on redirected stdout.
func runProjectSessionPTY(t *testing.T, cmd *exec.Cmd, expected string, after func()) cliResult {
	t.Helper()
	master, slave, err := pty.Open()
	sessionOK(t, err)
	defer func() { _ = master.Close(); _ = slave.Close() }()
	sessionOK(t, pty.Setsize(slave, &pty.Winsize{Rows: 30, Cols: 120}))
	initial, err := term.GetState(int(slave.Fd()))
	sessionOK(t, err)
	var out, stderr bytes.Buffer
	cmd.Stdin, cmd.Stdout, cmd.Stderr = slave, &out, &stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
	sessionOK(t, cmd.Start())
	wait := make(chan error, 1)
	go func() {
		wait <- cmd.Wait()
		close(wait)
	}()
	defer func() {
		_ = cmd.Process.Kill()
		select {
		case <-wait:
		case <-time.After(time.Second):
			t.Error("fixture did not stop after an interrupt")
		}
	}()
	type terminalOutput struct {
		text string
		err  error
	}
	shown := make(chan terminalOutput, 1)
	go func() {
		var received strings.Builder
		buf := make([]byte, 512)
		for {
			n, err := master.Read(buf)
			received.Write(buf[:n])
			if err != nil || strings.Contains(received.String(), expected) {
				shown <- terminalOutput{received.String(), err}
				if err == nil {
					_, _ = io.Copy(io.Discard, master)
				}
				return
			}
		}
	}()
	var waitErr error
	finished := false
	select {
	case got := <-shown:
		if !strings.Contains(got.text, expected) {
			select {
			case err := <-wait:
				t.Fatalf("unexpected terminal output %q: %v, exit %v, stderr %q", got.text, got.err, err, stderr.String())
			case <-time.After(time.Second):
				t.Fatalf("unexpected terminal output %q: %v", got.text, got.err)
			}
		}
	case waitErr = <-wait:
		finished = true
		select {
		case got := <-shown:
			if !strings.Contains(got.text, expected) {
				t.Fatalf("unexpected terminal output %q: %v", got.text, got.err)
			}
		case <-time.After(time.Second):
			t.Fatalf("session did not show %q", expected)
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("session did not show %q", expected)
	}
	if after != nil {
		after()
	}
	if !finished {
		select {
		case waitErr = <-wait:
		case <-time.After(10 * time.Second):
			t.Fatal("project session did not return")
		}
	}
	restored, err := term.GetState(int(slave.Fd()))
	if err != nil {
		restored, err = term.GetState(int(master.Fd()))
	}
	sessionOK(t, err)
	if !reflect.DeepEqual(initial, restored) {
		t.Fatal("project session left the terminal modes changed")
	}
	result := cliResult{out: out.String(), errOut: stderr.String()}
	if waitErr != nil {
		var exit *exec.ExitError
		if !errors.As(waitErr, &exit) {
			t.Fatal(waitErr)
		}
		result.code = exit.ExitCode()
	}
	return result
}
