package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/daemon"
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
