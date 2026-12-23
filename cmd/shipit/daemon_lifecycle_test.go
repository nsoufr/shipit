package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/daemon"
	"github.com/contribyard/shipit/internal/tracking"
)

// observedDaemon is the JSON of shipit daemon ps.
type observedDaemon struct {
	Status          string    `json:"status"`
	PID             int       `json:"pid"`
	StartedAt       time.Time `json:"started_at"`
	Version         string    `json:"shipit_version"`
	Executable      string    `json:"executable"`
	WorkingDir      string    `json:"working_dir"`
	Start           string    `json:"start"`
	ConfigDir       string    `json:"config_dir"`
	DataDir         string    `json:"data_dir"`
	RuntimeDir      string    `json:"runtime_dir"`
	LogFile         string    `json:"log_file"`
	ActiveRuns      int       `json:"active_runs"`
	ManagedSessions int       `json:"managed_sessions"`
	Runs            []struct {
		ProjectID      string `json:"project_id"`
		TaskID         string `json:"task_id"`
		Phase          string `json:"phase"`
		RunID          string `json:"run_id"`
		ManagedSession bool   `json:"managed_session"`
	} `json:"runs"`
}

type observedKill struct {
	Status          string `json:"status"`
	RuntimeDir      string `json:"runtime_dir"`
	PID             int    `json:"pid"`
	InterruptedRuns int    `json:"interrupted_runs"`
}

// killFixtureDaemon ends whatever daemon the fixture's runtime directory has,
// through the command under test, when the test is over.
func killFixtureDaemon(t *testing.T, f cliFixture) {
	t.Helper()
	t.Cleanup(func() {
		cmd := exec.Command(f.binary, "--runtime-dir", f.run, "daemon", "kill", "--force")
		cmd.Env = append(os.Environ(), "SHIPIT_CONFIG_DIR="+f.config, "SHIPIT_DATA_DIR="+f.data)
		if coverage := os.Getenv("SHIPIT_COVERAGE_DIR"); coverage != "" {
			cmd.Env = append(cmd.Env, "GOCOVERDIR="+coverage)
		}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Errorf("stop the fixture daemon: %v\n%s", err, out)
		}
	})
}

func noFixtureDaemon(t *testing.T, f cliFixture) {
	t.Helper()
	if _, err := (daemon.Client{RuntimeDir: f.run}).Health(t.Context()); !errors.Is(err, daemon.ErrUnavailable) {
		t.Fatalf("a daemon answers: %v", err)
	}
}

// detachedDaemons lists the live processes that bare shipit started for the
// fixture's runtime directory. A zombie has no command line.
func detachedDaemons(t *testing.T, f cliFixture) []int {
	t.Helper()
	entries, err := os.ReadDir("/proc")
	sessionOK(t, err)
	var pids []int
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue
		}
		raw, _ := os.ReadFile(filepath.Join("/proc", entry.Name(), "cmdline"))
		args := strings.Split(strings.TrimRight(string(raw), "\x00"), "\x00")
		if len(args) > 2 && args[0] == f.binary && args[len(args)-1] == "--detached" && strings.Contains(string(raw), "\x00"+f.run+"\x00") {
			pids = append(pids, pid)
		}
	}
	return pids
}

func TestDaemonLifecycleCLISmoke(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the fixture reads the daemon's process facts from /proc")
	}
	f := newCLIFixture(t)
	killFixtureDaemon(t, f)
	repo, _ := prepareOnboardingRepo(t, f)
	bin := filepath.Join(f.root, "providers")
	sessionOK(t, os.Mkdir(bin, 0700))
	exitHarness := filepath.Join(f.root, "exit-harness")
	t.Cleanup(func() { _ = os.WriteFile(exitHarness, nil, 0600) })
	sessionOK(t, os.WriteFile(filepath.Join(bin, "codex"), []byte("#!/bin/sh\nset -eu\ntest \"$1\" = --no-daemon\ntest -t 0\n"+
		"while [ ! -f "+quoteBuildFixtureArg(exitHarness)+" ]; do sleep 0.05; done\n"), 0700))
	shellPath := bin + ":" + os.Getenv("PATH")

	// Nothing runs yet. Only bare shipit on a terminal starts a daemon.
	notRunning := "shipit: No Shipit daemon is running for " + f.run + ". Run shipit in a terminal to start it.\n"
	if got := f.call(t, "daemon", "ps"); got.code != 3 || got.out != "" || got.errOut != notRunning {
		t.Fatalf("ps without a daemon: %+v", got)
	}
	jsonError(t, f.call(t, "--json", "daemon", "ps"), 3, "unavailable")
	if got := f.call(t, "daemon", "kill"); got.code != 0 || got.errOut != "" || got.out != "No Shipit daemon is running for "+f.run+".\n" {
		t.Fatalf("kill without a daemon: %+v", got)
	}
	if got := successJSON[observedKill](t, f, "daemon", "kill", "--force"); got != (observedKill{Status: "not_running", RuntimeDir: f.run}) {
		t.Fatalf("kill without a daemon: %+v", got)
	}
	if got := f.call(t, "health"); got.code != 3 || got.errOut != "shipit: The local daemon is unavailable. Run shipit in a terminal to start it.\n" {
		t.Fatalf("health without a daemon: %+v", got)
	}
	if got := f.call(t); got.code != 4 {
		t.Fatalf("bare shipit without a terminal: %+v", got)
	}
	jsonError(t, f.call(t, "--json", "project", "list"), 3, "unavailable")
	for _, args := range [][]string{{"daemon", "ps", "extra"}, {"daemon", "ps", "--force"}, {"daemon", "kill", "extra"}, {"daemon", "list"},
		{"daemon", "--detached", "ps"}, {"daemon", "--systemd-notify"}, {"daemon", "--launchd-identity", strings.Repeat("a", 64)}, {"service", "status"}} {
		jsonError(t, f.call(t, append([]string{"--json"}, args...)...), 2, "invalid_arguments")
	}
	for _, args := range [][]string{{"daemon", "--help"}, {"daemon", "ps", "--help"}, {"daemon", "kill", "--help"}} {
		if got := f.call(t, args...); got.code != 0 || !strings.Contains(got.out, "shipit [global options] daemon [ps | kill [--force]]") {
			t.Fatalf("help for %v: %+v", args, got)
		}
	}
	noFixtureDaemon(t, f)
	for _, path := range []string{f.data, f.run} {
		assertOnboardingAbsent(t, path)
	}

	// An agent session carries a run-scoped flow credential. The daemon
	// must never inherit that environment, terminal or not.
	agent := f.command(t)
	agent.Env = append(agent.Env, daemon.FlowLeaseEnv+"=agent-fixture")
	expect, _, _, wait := runOverviewTTYOrdered(t, agent)
	expect("shipit: The Shipit daemon is not running, and an agent session may not start it. Run shipit in your own terminal.")
	wait(4)
	noFixtureDaemon(t, f)
	assertOnboardingAbsent(t, f.data)

	// Bare shipit on a terminal starts the daemon from that shell.
	open := func() (func(...string), func(string), func(int)) {
		t.Helper()
		cmd := f.command(t)
		cmd.Dir = repo
		cmd.Env = append(cmd.Env, "PATH="+shellPath, "SHIPIT_TEST_SHELL_MARKER=inherited from the shell")
		expect, send, _, wait := runOverviewTTYOrdered(t, cmd)
		return expect, send, wait
	}
	expect, send, wait := open()
	expect("No registered projects")
	first := successJSON[observedDaemon](t, f, "daemon", "ps")
	logFile := filepath.Join(f.data, "daemon.log")
	if first.Status != "running" || first.PID <= 1 || first.Version != "0.1.0-dev" || first.Executable != f.binary || first.WorkingDir != repo ||
		first.Start != "automatic" || first.ConfigDir != f.config || first.DataDir != f.data || first.RuntimeDir != f.run ||
		first.LogFile != logFile || first.ActiveRuns != 0 || first.ManagedSessions != 0 || len(first.Runs) != 0 ||
		time.Since(first.StartedAt) < 0 || time.Since(first.StartedAt) > time.Minute {
		t.Fatalf("automatically started daemon: %+v", first)
	}
	send("q")
	wait(0)
	// The terminal's process group is gone and its hangup delivered. The
	// daemon is in its own session and keeps running.
	proc := filepath.Join("/proc", strconv.Itoa(first.PID))
	stat, err := os.ReadFile(filepath.Join(proc, "stat"))
	sessionOK(t, err)
	fields := strings.Fields(string(stat[bytes.LastIndexByte(stat, ')')+1:]))
	if fields[2] != strconv.Itoa(first.PID) || fields[3] != strconv.Itoa(first.PID) || fields[4] != "0" {
		t.Fatalf("daemon process group, session and terminal = %v", fields[2:5])
	}
	for fd, want := range map[string]string{"0": os.DevNull, "1": logFile, "2": logFile} {
		if target, err := os.Readlink(filepath.Join(proc, "fd", fd)); err != nil || target != want {
			t.Fatalf("daemon descriptor %s is %q, %v; want %q", fd, target, err, want)
		}
	}
	environ, err := os.ReadFile(filepath.Join(proc, "environ"))
	sessionOK(t, err)
	inherited := "\x00" + string(environ)
	for _, want := range []string{"PATH=" + shellPath, "SHIPIT_TEST_SHELL_MARKER=inherited from the shell", "SHIPIT_RUNTIME_DIR=" + f.run} {
		if !strings.Contains(inherited, "\x00"+want+"\x00") {
			t.Fatalf("daemon environment lacks %q: %q", want, environ)
		}
	}
	if strings.Contains(inherited, "\x00"+daemon.FlowLeaseEnv+"=") {
		t.Fatal("daemon inherited a flow credential")
	}
	if info, err := os.Lstat(logFile); err != nil || info.Mode() != 0600 {
		t.Fatalf("daemon log: %v, %v", info, err)
	}
	text := f.call(t, "daemon", "ps")
	if text.code != 0 || text.errOut != "" || text.out != fmt.Sprintf("Shipit daemon is running (PID %d)\n"+
		"  Started      %s, automatically from a shell\n  Version      0.1.0-dev\n  Executable   %s\n  Started in   %s\n"+
		"  Config       %s\n  Data         %s\n  Runtime      %s\n  Log          %s\n  Daemon runs  none in progress\n",
		first.PID, first.StartedAt.Format(time.RFC3339), f.binary, repo, f.config, f.data, f.run, logFile) {
		t.Fatalf("ps text: %+v", text)
	}

	// The next shell uses the daemon that is there.
	expect, send, wait = open()
	expect("No registered projects")
	send("q")
	wait(0)
	if again := successJSON[observedDaemon](t, f, "daemon", "ps"); again.PID != first.PID || !again.StartedAt.Equal(first.StartedAt) {
		t.Fatalf("a second shell replaced the daemon: %+v", again)
	}

	// The daemon finds the shell's tools: a card run starts the codex that
	// only the shell's PATH has.
	cmd := f.command(t, append([]string{"--json", "init"}, prepareOnboardingSkills(t, f)...)...)
	cmd.Dir = repo
	var registered observedOnboarding
	if got := runCommand(t, cmd); got.code != 0 || json.Unmarshal([]byte(got.out), &registered) != nil {
		t.Fatalf("register: %+v", got)
	}
	owner := string(registered.Owner)
	writeOnboardingFile(t, filepath.Join(f.config, "SKILL.md"), "---\nname: inspect\ndescription: Synthetic fixture\n---\nInspect the card.\n")
	writeOnboardingFile(t, filepath.Join(f.config, "config.json"), `{"version":1,"flows":{"test":{"phases":[`+
		`{"name":"intake","skills":{"inspect":"SKILL.md"},"autopilot":{"skill":"inspect","harness":"codex","retries":0}},`+
		`{"name":"done"}],"done":"done"}},"projects":{"`+owner+`":{"flow":"test","launch":{"codex":{"default":{"sandbox":"danger-full-access"}}}}}}`)
	successJSON[tracking.ExecutionControl](t, f, "project", "execution", "enable", "--project-id", owner, "--revision", "0", "--actor", "fixture")
	trigger := func(title string) (tracking.Task, daemon.PhaseRunReceipt) {
		t.Helper()
		card := successJSON[tracking.Task](t, f, "task", "create", "--project-id", owner, "--title", title)
		receipt := successJSON[daemon.PhaseRunReceipt](t, f, "flow", "trigger", "--project-id", owner, "--phase", "intake", "--task-id", string(card.ID))
		waitCLITask(t, f, registered.Owner, card.ID, tracking.StatusRunning, 8*time.Second)
		return card, receipt
	}
	activity := func(want int) observedDaemon {
		t.Helper()
		deadline := time.Now().Add(8 * time.Second)
		for {
			got := successJSON[observedDaemon](t, f, "daemon", "ps")
			if got.ActiveRuns == want && got.ManagedSessions == want {
				return got
			}
			if time.Now().After(deadline) {
				t.Fatalf("daemon activity did not reach %d: %+v", want, got)
			}
			time.Sleep(25 * time.Millisecond)
		}
	}
	card, receipt := trigger("Card in progress")
	busy := activity(1)
	if len(busy.Runs) != 1 || busy.Runs[0].ProjectID != owner || busy.Runs[0].TaskID != string(card.ID) || busy.Runs[0].Phase != "intake" ||
		busy.Runs[0].RunID != string(receipt.RunID) || !busy.Runs[0].ManagedSession || busy.PID != first.PID {
		t.Fatalf("daemon with a run: %+v", busy)
	}
	runLine := fmt.Sprintf("intake · task %s · run %s", card.ID, receipt.RunID)
	if got := f.call(t, "daemon", "ps"); got.code != 0 ||
		!strings.HasSuffix(got.out, "  Daemon runs  1 in progress, 1 managed session\n    "+runLine+" · managed session\n") {
		t.Fatalf("ps text with a run: %+v", got)
	}

	// Kill refuses while the run is in progress and names it.
	refusal := fmt.Sprintf("shipit: The Shipit daemon (PID %d) has 1 run in progress: %s. Let it finish, or rerun with --force to interrupt it.\n", first.PID, runLine)
	if got := f.call(t, "daemon", "kill"); got.code != 6 || got.out != "" || got.errOut != refusal {
		t.Fatalf("kill with a run in progress: %+v", got)
	}
	structured := f.call(t, "--json", "daemon", "kill")
	jsonError(t, structured, 6, "daemon_busy")
	var detail struct {
		Runs []struct {
			RunID string `json:"run_id"`
		} `json:"runs"`
	}
	if json.Unmarshal([]byte(structured.errOut), &detail) != nil || len(detail.Runs) != 1 || detail.Runs[0].RunID != string(receipt.RunID) {
		t.Fatalf("structured refusal: %s", structured.errOut)
	}
	if still := activity(1); still.PID != first.PID {
		t.Fatalf("the refused daemon changed: %+v", still)
	}

	// With the run settled, kill stops the daemon and returns once the
	// runtime directory is free.
	writeOnboardingFile(t, exitHarness, "")
	waitCLITask(t, f, registered.Owner, card.ID, tracking.StatusFailed, 8*time.Second)
	activity(0)
	if got := f.call(t, "daemon", "kill"); got.code != 0 || got.errOut != "" || got.out != fmt.Sprintf("Stopped the Shipit daemon (PID %d).\n", first.PID) {
		t.Fatalf("kill: %+v", got)
	}
	for _, name := range []string{"shipit.sock"} {
		assertOnboardingAbsent(t, filepath.Join(f.run, name))
	}
	if left := detachedDaemons(t, f); len(left) != 0 {
		t.Fatalf("daemon processes after kill: %v", left)
	}
	jsonError(t, f.call(t, "--json", "daemon", "ps"), 3, "unavailable")
	log, err := os.ReadFile(logFile)
	sessionOK(t, err)
	if !strings.HasSuffix(string(log), "Daemon stopped\n") {
		t.Fatalf("daemon log: %q", log)
	}

	// shipit daemon still runs in the foreground, and kill ends it too.
	foreground := f.command(t, "daemon")
	foreground.Env = append(foreground.Env, "PATH="+shellPath)
	var stdout, stderr bytes.Buffer
	foreground.Stdout, foreground.Stderr = &stdout, &stderr
	sessionOK(t, foreground.Start())
	exited := make(chan error, 1)
	go func() { exited <- foreground.Wait() }()
	t.Cleanup(func() { _ = foreground.Process.Kill() })
	var manual observedDaemon
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		got := f.call(t, "--json", "daemon", "ps")
		if got.code == 0 {
			sessionOK(t, json.Unmarshal([]byte(got.out), &manual))
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("foreground daemon did not answer: %+v", got)
		}
	}
	if manual.PID != foreground.Process.Pid || manual.Start != "foreground" || manual.LogFile != "" || manual.WorkingDir != f.root {
		t.Fatalf("foreground daemon: %+v", manual)
	}
	if got := f.call(t, "daemon", "ps"); got.code != 0 || !strings.Contains(got.out, ", in the foreground\n") ||
		!strings.Contains(got.out, "  Log          none: its output goes to its own terminal\n") {
		t.Fatalf("foreground ps text: %+v", got)
	}

	// A forced kill interrupts the run; the next daemon's startup recovery
	// reconciles it.
	sessionOK(t, os.Remove(exitHarness))
	card, _ = trigger("Card interrupted")
	activity(1)
	forced := successJSON[observedKill](t, f, "daemon", "kill", "--force")
	if forced != (observedKill{Status: "stopped", RuntimeDir: f.run, PID: manual.PID, InterruptedRuns: 1}) {
		t.Fatalf("forced kill: %+v", forced)
	}
	select {
	case err := <-exited:
		if err != nil || stdout.String() != "Daemon stopped\n" {
			t.Fatalf("foreground daemon exit: %v, %q, %q", err, stdout.String(), stderr.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the foreground daemon did not exit after kill")
	}
	expect, send, wait = open()
	expect("Card interrupted")
	send("q")
	wait(0)
	recovered := activity(0)
	if recovered.PID == manual.PID || recovered.Start != "automatic" {
		t.Fatalf("daemon after the forced kill: %+v", recovered)
	}
	if task := successJSON[tracking.Task](t, f, "task", "get", "--project-id", owner, "--task-id", string(card.ID)); task.Status == tracking.StatusRunning {
		t.Fatalf("the interrupted card still runs after recovery: %+v", task)
	}
	if got := f.call(t, "daemon", "kill"); got.code != 0 || !strings.HasPrefix(got.out, "Stopped the Shipit daemon") {
		t.Fatalf("final kill: %+v", got)
	}
}

func TestDaemonAutostartRaceCLI(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the fixture counts daemon processes in /proc")
	}
	f := newCLIFixture(t)
	killFixtureDaemon(t, f)
	type shell struct {
		expect func(...string)
		send   func(string)
		wait   func(int)
	}
	var shells []shell
	for range 3 {
		expect, send, _, wait := runOverviewTTYOrdered(t, f.command(t))
		shells = append(shells, shell{expect, send, wait})
	}
	for _, shell := range shells {
		shell.expect("No registered projects")
	}
	running := successJSON[observedDaemon](t, f, "daemon", "ps")
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		pids := detachedDaemons(t, f)
		if len(pids) == 1 && pids[0] == running.PID {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("daemon processes = %v, the socket answers as %d", pids, running.PID)
		}
	}
	// Every shell works with the one daemon.
	successJSON[tracking.Project](t, f, "project", "create", "--name", "Shared daemon", "--project-id", strings.Repeat("c", 64))
	for _, shell := range shells {
		shell.send("r")
		shell.expect("Shared daemon")
		shell.send("q")
		shell.wait(0)
	}
	if got := successJSON[observedDaemon](t, f, "daemon", "ps"); got.PID != running.PID {
		t.Fatalf("the daemon changed: %+v", got)
	}
}

func TestDaemonAutostartFailureNamesTheLog(t *testing.T) {
	f := newCLIFixture(t)
	// Another daemon owns the same database through a different runtime
	// directory, so the daemon started here cannot become ready.
	other := f
	other.run = filepath.Join(f.root, "other-run")
	stop := other.startDaemon(t, "daemon")
	defer stop(syscall.SIGTERM)
	expect, _, _, wait := runOverviewTTY(t, f.command(t))
	logFile := filepath.Join(f.data, "daemon.log")
	expect("shipit: The Shipit daemon did not become ready. See " + logFile + ".")
	wait(3)
	noFixtureDaemon(t, f)
	log, err := os.ReadFile(logFile)
	if err != nil || !strings.Contains(string(log), "shipit: The runtime directory or database is already in use.\n") {
		t.Fatalf("daemon log: %q, %v", log, err)
	}

	// A data directory the daemon would refuse is refused before anything starts.
	unsafe := newCLIFixture(t)
	sessionOK(t, os.WriteFile(unsafe.data, nil, 0600))
	expect, _, _, wait = runOverviewTTY(t, unsafe.command(t))
	expect("shipit: The daemon data directory, runtime directory or socket path is unsafe.")
	wait(1)
	noFixtureDaemon(t, unsafe)
}
