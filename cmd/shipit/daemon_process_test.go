package main

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/daemon"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/tracking"
)

func TestAwaitDaemon(t *testing.T) {
	never := make(chan time.Time)
	answers := func(ready ...bool) func() bool {
		return func() bool {
			next := ready[0]
			if len(ready) > 1 {
				ready = ready[1:]
			}
			return next
		}
	}
	exit := func(code int) chan int {
		exited := make(chan int, 1)
		exited <- code
		return exited
	}
	tick := func(n int) chan time.Time {
		ticks := make(chan time.Time, n)
		for range n {
			ticks <- time.Time{}
		}
		return ticks
	}
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	limit := make(chan time.Time, 1)
	limit <- time.Time{}
	for _, tt := range []struct {
		name   string
		ctx    context.Context
		ready  func() bool
		exited chan int
		tick   chan time.Time
		limit  chan time.Time
		want   bool
	}{
		{"ready at once", t.Context(), answers(true), nil, nil, never, true},
		{"ready after two ticks", t.Context(), answers(false, false, true), nil, tick(2), never, true},
		{"the started process failed", t.Context(), answers(false), exit(1), nil, never, false},
		{"another shell's daemon owns the runtime", t.Context(), answers(false, false, true), exit(daemonRuntimeBusyExit), tick(1), never, true},
		{"another daemon never becomes ready", t.Context(), answers(false), exit(daemonRuntimeBusyExit), nil, limit, false},
		{"interrupted", canceled, answers(false), nil, nil, never, false},
	} {
		if got := awaitDaemon(tt.ctx, tt.ready, tt.exited, tt.tick, tt.limit); got != tt.want {
			t.Errorf("%s: awaitDaemon = %t", tt.name, got)
		}
	}
}

func TestStartDaemonFailures(t *testing.T) {
	root := shortTempDir(t)
	cfg := daemon.Config{DataDir: filepath.Join(root, "data"), RuntimeDir: filepath.Join(root, "run"), ConfigFile: "/config.json"}
	client := daemon.Client{RuntimeDir: cfg.RuntimeDir}
	logFile := filepath.Join(cfg.DataDir, "daemon.log")
	notReady := problem{"daemon_start", "The Shipit daemon did not become ready. See " + logFile + ".", 3}

	if err := startDaemon(t.Context(), client, filepath.Join(root, "missing"), cfg); err != notReady {
		t.Fatalf("missing executable: %v", err)
	}
	if log, err := os.ReadFile(logFile); err != nil || !strings.HasPrefix(string(log), "shipit: could not start the daemon: ") {
		t.Fatalf("log after a failed start: %q, %v", log, err)
	}

	// The started process receives the resolved directories and exits
	// without becoming a daemon.
	record := filepath.Join(root, "arguments")
	failing := filepath.Join(root, "failing")
	sessionOK(t, os.WriteFile(failing, []byte("#!/bin/sh\nprintf '%s\\n' \"$@\" > "+quoteBuildFixtureArg(record)+"\nexit 1\n"), 0700))
	if err := startDaemon(t.Context(), client, failing, cfg); err != notReady {
		t.Fatalf("failing executable: %v", err)
	}
	arguments, err := os.ReadFile(record)
	sessionOK(t, err)
	if want := "--config-dir\n/\n--data-dir\n" + cfg.DataDir + "\n--runtime-dir\n" + cfg.RuntimeDir + "\ndaemon\n--detached\n"; string(arguments) != want {
		t.Fatalf("daemon arguments = %q, want %q", arguments, want)
	}

	// An interrupted wait ends with the interrupt, not as a failed start.
	waiting := filepath.Join(root, "waiting")
	sessionOK(t, os.WriteFile(waiting, []byte("#!/bin/sh\nexec sleep 1\n"), 0700))
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if err := startDaemon(canceled, client, waiting, cfg); !errors.Is(err, context.Canceled) {
		t.Fatalf("interrupted start: %v", err)
	}

	cfg.DataDir = "relative"
	if err := startDaemon(t.Context(), client, failing, cfg); !errors.Is(err, daemon.ErrUnsafePath) {
		t.Fatalf("unsafe data directory: %v", err)
	}
}

// daemonPeer answers every request on a private runtime socket with reply
// and keeps each connection open until the test ends.
func daemonPeer(t *testing.T, reply string) globalOptions {
	t.Helper()
	dir := filepath.Join(shortTempDir(t), "run")
	sessionOK(t, os.Mkdir(dir, 0700))
	listener, err := net.Listen("unix", filepath.Join(dir, "shipit.sock"))
	sessionOK(t, err)
	sessionOK(t, os.Chmod(filepath.Join(dir, "shipit.sock"), 0600))
	done := make(chan struct{})
	t.Cleanup(func() { close(done); _ = listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				if _, err := bufio.NewReader(conn).ReadString('\n'); err == nil {
					_, _ = io.WriteString(conn, reply+"\n")
					<-done
				}
			}()
		}
	}()
	return globalOptions{runtimeDir: dir, configDir: dir, dataDir: dir}
}

func TestDaemonControlReportsWhatTheDaemonAnswers(t *testing.T) {
	previous := daemonStopWait
	daemonStopWait = 30 * time.Millisecond
	t.Cleanup(func() { daemonStopWait = previous })

	pending := daemonPeer(t, `{"version":1,"result":{"stopping":true,"pid":41,"active_runs":0,"runs":null}}`)
	_, err := daemonControl(t.Context(), pending, "kill", nil)
	if want := (problem{"daemon_stop_pending", "The Shipit daemon (PID 41) accepted the stop and has not exited yet. Check shipit daemon ps before starting another.", 7}); err != want {
		t.Fatalf("pending stop: %v", err)
	}

	garbled := daemonPeer(t, `{"version":2}`)
	for _, action := range []string{"ps", "kill"} {
		if _, err := daemonControl(t.Context(), garbled, action, nil); !errors.Is(err, daemon.ErrProtocol) || diagnose(err).Code != "protocol_error" {
			t.Fatalf("%s with an incompatible daemon: %v", action, err)
		}
	}
	if _, err := daemonControl(t.Context(), globalOptions{runtimeDir: "relative"}, "ps", nil); !errors.Is(err, daemon.ErrUnsafePath) {
		t.Fatalf("relative runtime directory: %v", err)
	}
}

func TestDaemonProcessAndKillText(t *testing.T) {
	owner := project.ID(strings.Repeat("a", 64))
	runs := []daemon.ActiveRun{
		{ProjectID: owner, TaskID: tracking.TaskID(strings.Repeat("1", 32)), Phase: "build", RunID: "run_" + tracking.RunID(strings.Repeat("1", 32)), ManagedSession: true},
		{ProjectID: owner, Phase: "scan", RunID: "run_" + tracking.RunID(strings.Repeat("2", 32))},
	}
	started := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	got := humanResult(daemonProcess{"running", daemon.Process{PID: 7, StartedAt: started, Version: "1.0.0", Executable: "/bin/shipit", WorkingDir: "/work",
		Start: daemon.StartForeground, ConfigDir: "/c", DataDir: "/d", RuntimeDir: "/r", ActiveRuns: 5, ManagedSessions: 2, Runs: runs}})
	want := "Shipit daemon is running (PID 7)\n  Started      2026-12-23T10:00:00Z, in the foreground\n  Version      1.0.0\n  Executable   /bin/shipit\n" +
		"  Started in   /work\n  Config       /c\n  Data         /d\n  Runtime      /r\n  Log          none: its output goes to its own terminal\n" +
		"  Daemon runs  5 in progress, 2 managed sessions\n" +
		"    build · task " + strings.Repeat("1", 32) + " · run run_" + strings.Repeat("1", 32) + " · managed session\n" +
		"    scan · run run_" + strings.Repeat("2", 32) + "\n    and 3 more\n"
	if got != want {
		t.Fatalf("ps text = %q, want %q", got, want)
	}
	if got := listRuns(runs, 5); got != "build · task "+strings.Repeat("1", 32)+" · run run_"+strings.Repeat("1", 32)+"; scan · run run_"+strings.Repeat("2", 32)+"; and 3 more" {
		t.Fatalf("listed runs = %q", got)
	}
	if countRuns(1)+pronoun(1)+countRuns(4)+pronoun(4) != "1 runit4 runsthem" {
		t.Fatal("run counts")
	}
	for kill, want := range map[daemonKill]string{
		{Status: "not_running", RuntimeDir: "/r"}:                         "No Shipit daemon is running for /r.\n",
		{Status: "stopped", RuntimeDir: "/r", PID: 7}:                     "Stopped the Shipit daemon (PID 7).\n",
		{Status: "stopped", RuntimeDir: "/r", PID: 7, InterruptedRuns: 1}: "Stopped the Shipit daemon (PID 7). 1 daemon run was interrupted; the next daemon reconciles it when it starts.\n",
		{Status: "stopped", RuntimeDir: "/r", PID: 7, InterruptedRuns: 3}: "Stopped the Shipit daemon (PID 7). 3 daemon runs were interrupted; the next daemon reconciles them when it starts.\n",
	} {
		if got := humanResult(kill); got != want {
			t.Errorf("kill text = %q, want %q", got, want)
		}
	}
}
