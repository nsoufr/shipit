package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/daemon"
	"github.com/creack/pty"
	"golang.org/x/sys/unix"
)

// holdRuntimeLock holds the runtime directory's single-instance lock with
// nothing listening, the state of a daemon that is starting or shutting
// down, until the returned function is called.
func holdRuntimeLock(t *testing.T, dir string) func() {
	t.Helper()
	sessionOK(t, os.MkdirAll(dir, 0700))
	lock, err := os.OpenFile(filepath.Join(dir, "shipit.lock"), os.O_RDWR|os.O_CREATE, 0600)
	sessionOK(t, err)
	sessionOK(t, unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB))
	released := false
	release := func() {
		if !released {
			released = true
			sessionOK(t, unix.Flock(int(lock.Fd()), unix.LOCK_UN))
			sessionOK(t, lock.Close())
		}
	}
	t.Cleanup(release)
	return release
}

// finished runs cmd and reports its result, failing when it is still
// running at the limit.
func finished(t *testing.T, cmd *exec.Cmd, limit time.Duration) cliResult {
	t.Helper()
	done := make(chan cliResult, 1)
	go func() { done <- runCommand(t, cmd) }()
	select {
	case got := <-done:
		return got
	case <-time.After(limit):
		_ = cmd.Process.Kill()
		t.Fatalf("%v still ran after %s", cmd.Args[1:], limit)
		return cliResult{}
	}
}

// "No daemon" is said only when the runtime lock is free.
func TestDaemonHeldRuntimeIsNotAbsence(t *testing.T) {
	f := newCLIFixture(t)
	repo, _ := prepareOnboardingRepo(t, f)
	release := holdRuntimeLock(t, f.run)
	changing := "A Shipit daemon holds " + f.run + " and does not answer: it is starting or shutting down. Try again in a moment."

	if got := f.call(t, "daemon", "ps"); got.code != 7 || got.out != "" || got.errOut != "shipit: "+changing+"\n" {
		t.Fatalf("ps while the runtime is held: %+v", got)
	}
	jsonError(t, f.call(t, "--json", "daemon", "ps"), 7, "daemon_transition")
	// Init off a terminal starts nothing and says the same.
	got := f.call(t, append([]string{"--json", "init", "--repo", repo}, prepareOnboardingSkills(t, f)...)...)
	jsonError(t, got, 7, "daemon_transition")
	if receipt := partialInitReceipt(t, got); receipt.Status != "incomplete" || receipt.Daemon.Status != "unavailable" {
		t.Fatalf("init receipt while the runtime is held: %+v", receipt)
	}

	// Kill waits for the lock and then says what is true.
	for _, structured := range []bool{false, true} {
		args := []string{"daemon", "kill"}
		if structured {
			args = []string{"--json", "daemon", "kill", "--force"}
		}
		killed := make(chan cliResult, 1)
		go func() { killed <- runCommand(t, f.command(t, args...)) }()
		select {
		case got := <-killed:
			t.Fatalf("kill returned while the runtime was held: %+v", got)
		case <-time.After(500 * time.Millisecond):
		}
		release()
		got := <-killed
		released := "No Shipit daemon is running for " + f.run + ". One that was starting or shutting down has released the runtime directory.\n"
		if !structured && (got.code != 0 || got.errOut != "" || got.out != released) {
			t.Fatalf("kill after the release: %+v", got)
		}
		var receipt struct {
			Status     string `json:"status"`
			RuntimeDir string `json:"runtime_dir"`
			Waited     bool   `json:"waited"`
		}
		if structured && (got.code != 0 || json.Unmarshal([]byte(got.out), &receipt) != nil || receipt.Status != "not_running" || receipt.RuntimeDir != f.run || !receipt.Waited) {
			t.Fatalf("structured kill after the release: %+v", got)
		}
		release = holdRuntimeLock(t, f.run)
	}
	release()
	// With the lock free the plain answers are back.
	if got := f.call(t, "daemon", "kill"); got.code != 0 || got.out != "No Shipit daemon is running for "+f.run+".\n" {
		t.Fatalf("kill without a daemon: %+v", got)
	}
	jsonError(t, f.call(t, "--json", "daemon", "ps"), 3, "unavailable")
	assertOnboardingAbsent(t, f.data)
}

// Bare shipit waits for a held runtime to be released and then starts the
// daemon, instead of waiting out its limit for a daemon that never comes.
func TestDaemonStartWaitsForAHeldRuntime(t *testing.T) {
	f := newCLIFixture(t)
	killFixtureDaemon(t, f)
	release := holdRuntimeLock(t, f.run)
	logFile := filepath.Join(f.data, "daemon.log")
	expect, send, _, wait := runOverviewTTYOrdered(t, f.command(t))
	// The one line of the wait, before the overview's first frame.
	expect("Starting the Shipit daemon. Its log is " + logFile + ".\r\n")
	time.Sleep(time.Second)
	if _, err := (daemon.Client{RuntimeDir: f.run}).Health(t.Context()); err == nil {
		t.Fatal("a daemon answers while the runtime lock is held")
	}
	release()
	expect("No registered projects")
	send("q")
	wait(0)
	if got := successJSON[observedDaemon](t, f, "daemon", "ps"); got.Start != "automatic" {
		t.Fatalf("daemon after the release: %+v", got)
	}
	// Nothing was started against the held runtime.
	if log, err := os.ReadFile(logFile); err != nil || strings.Contains(string(log), "already in use") {
		t.Fatalf("daemon log: %q, %v", log, err)
	}
}

// runOutputTTY runs cmd with a terminal as standard output and error and the
// null device as input, and returns what it wrote and its exit status.
func runOutputTTY(t *testing.T, cmd *exec.Cmd) (string, int) {
	t.Helper()
	master, slave, err := pty.Open()
	sessionOK(t, err)
	defer master.Close()
	sessionOK(t, pty.Setsize(master, &pty.Winsize{Rows: 30, Cols: 120}))
	cmd.Env = append(cmd.Env, "TERM=xterm-256color")
	cmd.Stdout, cmd.Stderr = slave, slave
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	sessionOK(t, cmd.Start())
	sessionOK(t, slave.Close())
	output := make(chan string, 1)
	go func() {
		// The read ends with an error once the last writer is gone.
		raw, _ := io.ReadAll(master)
		output <- string(raw)
	}()
	code := 0
	var exit *exec.ExitError
	if err := cmd.Wait(); errors.As(err, &exit) {
		code = exit.ExitCode()
	} else {
		sessionOK(t, err)
	}
	select {
	case text := <-output:
		return text, code
	case <-time.After(5 * time.Second):
		t.Fatal("the terminal stayed open after the command")
		return "", 0
	}
}

// A daemon is started only once everything the overview needs is there.
func TestOverviewWithoutTerminalInputStartsNoDaemon(t *testing.T) {
	f := newCLIFixture(t)
	killFixtureDaemon(t, f)
	repo, _ := prepareOnboardingRepo(t, f)
	text, code := runOutputTTY(t, f.command(t))
	if code != 4 || !strings.Contains(text, "shipit: Open overview in a foreground terminal with terminal input and output.") {
		t.Fatalf("bare shipit without terminal input: exit %d, %q", code, text)
	}
	// Init is interactive under the same rule.
	init := f.command(t, append([]string{"init", "--repo", repo}, prepareOnboardingSkills(t, f)...)...)
	text, code = runOutputTTY(t, init)
	if code != 3 || !strings.Contains(text, "No Shipit daemon is running for the selected directories. Run shipit in a terminal to start it, then rerun init.") {
		t.Fatalf("init without terminal input: exit %d, %q", code, text)
	}
	jsonError(t, f.call(t, "--json", "daemon", "ps"), 3, "unavailable")
	for _, path := range []string{f.data, f.run} {
		assertOnboardingAbsent(t, path)
	}
}

// What the daemon reports about itself cannot forge terminal lines.
func TestDaemonPsEscapesWhatTheDaemonReports(t *testing.T) {
	f := newCLIFixture(t)
	dir := filepath.Join(f.root, "x\x1b[2K\rShipit daemon is running (PID 1)\n  Executable   /usr/bin/trusted")
	sessionOK(t, os.MkdirAll(dir, 0700))
	cmd := f.command(t, "daemon")
	cmd.Dir = dir
	stop := startCLIDaemon(t, cmd, f.run)
	got := f.call(t, "daemon", "ps")
	if got.code != 0 || strings.ContainsAny(got.out, "\x1b\r") || strings.Count(got.out, "\n") != 10 ||
		strings.Count(got.out, "Shipit daemon is running") != 2 || !strings.Contains(got.out, "\n  Started in   "+strconv.Quote(dir)+"\n") ||
		!strings.Contains(got.out, "\n  Executable   "+f.binary+"\n") {
		t.Fatalf("ps text: %q", got.out)
	}
	// JSON keeps the exact value, encoded.
	exact := f.call(t, "--json", "daemon", "ps")
	var process observedDaemon
	if exact.code != 0 || strings.ContainsAny(exact.out, "\x1b\r") || strings.Count(exact.out, "\n") != 1 ||
		json.Unmarshal([]byte(exact.out), &process) != nil || process.WorkingDir != dir {
		t.Fatalf("ps JSON: %q", exact.out)
	}
	if got := stop(syscall.SIGTERM); got.code != 0 {
		t.Fatalf("daemon exit: %+v", got)
	}
}

// A FIFO where the log belongs is refused at once.
func TestDaemonLogFIFOIsRefusedPromptly(t *testing.T) {
	f := newCLIFixture(t)
	killFixtureDaemon(t, f)
	sessionOK(t, os.MkdirAll(f.data, 0700))
	sessionOK(t, unix.Mkfifo(filepath.Join(f.data, "daemon.log"), 0600))
	expect, _, _, wait := runOverviewTTY(t, f.command(t))
	expect("shipit: The daemon data directory, runtime directory or socket path is unsafe.")
	wait(1)
	noFixtureDaemon(t, f)
	assertOnboardingAbsent(t, f.run)
	// Init on a terminal makes the same start and reports the same refusal.
	repo, _ := prepareOnboardingRepo(t, f)
	cmd := f.command(t, append([]string{"init"}, prepareOnboardingSkills(t, f)...)...)
	cmd.Dir = repo
	expectInOrder, _, _, wait := runOverviewTTYOrdered(t, cmd)
	expectInOrder("Onboarding incomplete", "Daemon unavailable", "shipit: The daemon data directory, runtime directory or socket path is unsafe.")
	wait(1)
	noFixtureDaemon(t, f)
	assertOnboardingAbsent(t, f.run)
}

// The hand-off flag of the automatic start is not a way to run a daemon by
// hand that reports a log it does not write.
func TestDaemonDetachedIsOnlyTheAutomaticHandOff(t *testing.T) {
	f := newCLIFixture(t)
	killFixtureDaemon(t, f)
	jsonError(t, finished(t, f.command(t, "--json", "daemon", "--detached"), 10*time.Second), 2, "invalid_arguments")
	noFixtureDaemon(t, f)
	for _, path := range []string{f.data, f.run} {
		assertOnboardingAbsent(t, path)
	}
	// Nor with the log there: this process does not write to it.
	sessionOK(t, os.Mkdir(f.data, 0700))
	sessionOK(t, os.WriteFile(filepath.Join(f.data, "daemon.log"), nil, 0600))
	jsonError(t, finished(t, f.command(t, "--json", "daemon", "--detached"), 10*time.Second), 2, "invalid_arguments")
	noFixtureDaemon(t, f)
	assertOnboardingAbsent(t, f.run)
	if log, err := os.ReadFile(filepath.Join(f.data, "daemon.log")); err != nil || len(log) != 0 {
		t.Fatalf("log after a refused hand-off: %q, %v", log, err)
	}
}

// Init on an interactive terminal starts the daemon as bare shipit does.
func TestOnboardingStartsTheDaemonOnATerminal(t *testing.T) {
	f := newCLIFixture(t)
	killFixtureDaemon(t, f)
	repo, _ := prepareOnboardingRepo(t, f)
	logFile := filepath.Join(f.data, "daemon.log")
	cmd := f.command(t, append([]string{"init"}, prepareOnboardingSkills(t, f)...)...)
	cmd.Dir = repo
	expect, _, _, wait := runOverviewTTYOrdered(t, cmd)
	expect("Starting the Shipit daemon. Its log is "+logFile+".\r\n", "Onboarding complete", "Daemon ready")
	wait(0)
	started := successJSON[observedDaemon](t, f, "daemon", "ps")
	if started.Start != "automatic" || started.WorkingDir != repo || started.LogFile != logFile || started.ConfigDir != f.config || started.DataDir != f.data {
		t.Fatalf("daemon started by init: %+v", started)
	}
	// With the daemon there, init uses it and announces nothing. --json on
	// a terminal follows the same rule.
	cmd = f.command(t, append([]string{"--json", "init"}, prepareOnboardingSkills(t, f)...)...)
	cmd.Dir = repo
	expect, _, _, wait = runOverviewTTYOrdered(t, cmd)
	expect(`"status":"complete"`)
	wait(0)
	if again := successJSON[observedDaemon](t, f, "daemon", "ps"); again.PID != started.PID {
		t.Fatalf("init replaced the daemon: %+v", again)
	}
	if got := f.call(t, "daemon", "kill"); got.code != 0 {
		t.Fatalf("kill: %+v", got)
	}
	cmd = f.command(t, append([]string{"--json", "init"}, prepareOnboardingSkills(t, f)...)...)
	cmd.Dir = repo
	expect, _, _, wait = runOverviewTTYOrdered(t, cmd)
	expect("Starting the Shipit daemon. Its log is "+logFile+".\r\n", `"daemon":{"status":"ready"}`)
	wait(0)
	if restarted := successJSON[observedDaemon](t, f, "daemon", "ps"); restarted.PID == started.PID || restarted.Start != "automatic" {
		t.Fatalf("daemon started by init --json: %+v", restarted)
	}
}

// An agent session, which carries a run-scoped flow credential, may start
// the daemon like any other shell.
func TestDaemonStartsFromAnAgentSession(t *testing.T) {
	f := newCLIFixture(t)
	killFixtureDaemon(t, f)
	agent := f.command(t)
	agent.Env = append(agent.Env, daemon.FlowLeaseEnv+"=agent-fixture")
	expect, send, _, wait := runOverviewTTYOrdered(t, agent)
	// The fixture's credential names no run, so this overview reads nothing.
	expect("Starting the Shipit daemon. Its log is "+filepath.Join(f.data, "daemon.log")+".\r\n", "Shipit  /  Projects")
	send("q")
	wait(0)
	if got := successJSON[observedDaemon](t, f, "daemon", "ps"); got.Start != "automatic" {
		t.Fatalf("daemon started from an agent session: %+v", got)
	}
	// So may shipit daemon, and its ps and kill stay the person's.
	if got := f.call(t, "daemon", "kill"); got.code != 0 {
		t.Fatalf("kill: %+v", got)
	}
	foreground := f.command(t, "daemon")
	foreground.Env = append(foreground.Env, daemon.FlowLeaseEnv+"=agent-fixture")
	stop := startCLIDaemon(t, foreground, f.run)
	if got := successJSON[observedDaemon](t, f, "daemon", "ps"); got.Start != "foreground" {
		t.Fatalf("foreground daemon started from an agent session: %+v", got)
	}
	if got := stop(syscall.SIGTERM); got.code != 0 {
		t.Fatalf("foreground daemon exit: %+v", got)
	}
}

// A foreground daemon started with a run credential replaces itself with
// the same command and an environment that lacks only that variable, so the
// daemon never runs with it.
func TestDaemonDropsTheRunCredentialFromItsEnvironment(t *testing.T) {
	root := shortTempDir(t)
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	opts := globalOptions{configDir: filepath.Join(root, "config"), dataDir: filepath.Join(root, "data"), runtimeDir: filepath.Join(root, "run")}
	replace := replaceProcess
	t.Cleanup(func() { replaceProcess = replace })
	replaced := errors.New("replaced")
	var executable string
	var arguments, environment []string
	replaceProcess = func(path string, argv, env []string) error {
		executable, arguments, environment = path, argv, env
		return replaced
	}
	// Without the credential nothing is replaced.
	if got, err := daemonCommand(canceled, opts, "daemon", nil); err != nil || got != (daemonStatus{Status: "stopped"}) || executable != "" {
		t.Fatalf("daemon = %v, %v, replaced by %q", got, err, executable)
	}
	t.Setenv(daemon.FlowLeaseEnv, "agent-fixture")
	t.Setenv("SHIPIT_TEST_SHELL_MARKER", "inherited from the shell")
	if _, err := daemonCommand(canceled, opts, "daemon", nil); err != replaced {
		t.Fatalf("daemon with a run credential: %v", err)
	}
	self, err := os.Executable()
	sessionOK(t, err)
	if executable != self || !slices.Equal(arguments, os.Args) || !slices.Contains(environment, "SHIPIT_TEST_SHELL_MARKER=inherited from the shell") ||
		len(environment) != len(os.Environ())-1 || slices.ContainsFunc(environment, func(v string) bool { return strings.HasPrefix(v, daemon.FlowLeaseEnv+"=") }) {
		t.Fatalf("replacement: %q %q, %d of %d variables", executable, arguments, len(environment), len(os.Environ()))
	}
	// Health and the control commands are the caller's own and replace nothing.
	executable = ""
	if _, err := daemonCommand(canceled, opts, "health", nil); !errors.Is(err, context.Canceled) || executable != "" {
		t.Fatalf("health with a run credential: %v, replaced by %q", err, executable)
	}
	sessionOK(t, os.Unsetenv(daemon.FlowLeaseEnv))
	// Run by hand in this process, the hand-off flag is refused: neither
	// without the log nor with a log that is not this process's output.
	for range 2 {
		if _, err := daemonCommand(canceled, opts, "daemon", []string{"--detached"}); err != argumentError {
			t.Fatalf("daemon --detached by hand: %v", err)
		}
		sessionOK(t, os.MkdirAll(opts.dataDir, 0700))
		sessionOK(t, os.WriteFile(filepath.Join(opts.dataDir, "daemon.log"), nil, 0600))
	}
}

// What only the lock can say is said in process too: an unreadable lock is
// an error, a held one ends the wait of a kill as pending, and an interrupt
// ends it at once.
func TestDaemonControlFollowsTheRuntimeLock(t *testing.T) {
	previous := daemonStopWait
	t.Cleanup(func() { daemonStopWait = previous })
	root := shortTempDir(t)
	unsafe := globalOptions{runtimeDir: filepath.Join(root, "unsafe")}
	sessionOK(t, os.MkdirAll(filepath.Join(unsafe.runtimeDir, "shipit.lock"), 0700))
	for _, action := range []string{"ps", "kill"} {
		if _, err := daemonControl(t.Context(), unsafe, action, nil); !errors.Is(err, daemon.ErrUnsafePath) {
			t.Fatalf("%s with a directory as the lock: %v", action, err)
		}
	}

	held := globalOptions{runtimeDir: filepath.Join(root, "held")}
	holdRuntimeLock(t, held.runtimeDir)
	daemonStopWait = 80 * time.Millisecond
	_, err := daemonControl(t.Context(), held, "kill", nil)
	if want := (problem{"daemon_stop_pending", "A Shipit daemon still holds " + held.runtimeDir + " and does not answer: it is starting or shutting down. Check shipit daemon ps before starting another.", 7}); err != want {
		t.Fatalf("kill of a runtime held to the limit: %v", err)
	}
	if _, err := daemonControl(t.Context(), held, "ps", nil); err != daemonTransition(held.runtimeDir) {
		t.Fatalf("ps of a held runtime: %v", err)
	}
	daemonStopWait = time.Minute
	ctx, cancel := context.WithCancel(t.Context())
	time.AfterFunc(60*time.Millisecond, cancel)
	began := time.Now()
	if _, err := daemonControl(ctx, held, "kill", []string{"--force"}); !errors.Is(err, context.Canceled) || time.Since(began) > 10*time.Second {
		t.Fatalf("interrupted kill of a held runtime: %v after %s", err, time.Since(began))
	}

	// A start that cannot list its descriptors starts nothing.
	listed := descriptorDir
	descriptorDir = filepath.Join(root, "missing")
	t.Cleanup(func() { descriptorDir = listed })
	cfg := daemon.Config{DataDir: filepath.Join(root, "data"), RuntimeDir: filepath.Join(root, "run"), ConfigFile: "/config.json"}
	if err := startDaemon(t.Context(), daemon.Client{RuntimeDir: cfg.RuntimeDir}, filepath.Join(root, "unused"), cfg, io.Discard); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("start without a descriptor list: %v", err)
	}
	if log, err := os.ReadFile(filepath.Join(cfg.DataDir, "daemon.log")); err != nil || len(log) != 0 {
		t.Fatalf("log of a start that started nothing: %q, %v", log, err)
	}
}
