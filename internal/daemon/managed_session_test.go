package daemon

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/sessionhost"
	"github.com/contribyard/shipit/internal/tracking"
)

func TestManagedCodexUsesInteractiveCommand(t *testing.T) {
	path := nativeFixturePath(t, "#!/bin/sh\nexit 0\n")
	w := autopilotWorker{cfg: Config{nativeCodexPath: path}}
	cmd, err := w.interactiveCodex(t.TempDir(), "approved skill", config.LaunchProfile{Model: "model", Sandbox: "workspace-write", Approval: "on-request"})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{path, "--no-daemon", "-m", "model", "--sandbox=workspace-write", "-a", "on-request", "approved skill"}
	if !slices.Equal(cmd.Args, want) {
		t.Fatalf("command = %q, want %q", cmd.Args, want)
	}
}

func TestManagedSessionStartupRequestsStopForOrphanedRuns(t *testing.T) {
	runtime := t.TempDir()
	if err := stopOrphanedInteractiveSessions(runtime); err != nil {
		t.Fatal(err)
	}
	base := filepath.Join(runtime, managedSessionDirectory)
	exact := filepath.Join(base, "run_0123456789abcdef0123456789abcdef")
	unrelated := filepath.Join(base, "manual-pane")
	for _, dir := range []string{exact, unrelated} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := stopOrphanedInteractiveSessions(runtime); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(exact, sessionhost.ManagedStop)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(unrelated, sessionhost.ManagedStop)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("unrelated session was stopped or could not be checked", err)
	}
}

func TestInteractiveCompletionsUseObservedTermination(t *testing.T) {
	for _, tc := range []struct {
		code int
		stop tracking.HarnessOutcome
		want tracking.HarnessOutcome
	}{
		{-2, "", tracking.HarnessStartFailed},
		{-3, "", tracking.HarnessUncertain},
		{256, "", tracking.HarnessUncertain},
		{0, "", tracking.HarnessMissingResult},
		{7, "", tracking.HarnessExitFailed},
		{-1, tracking.HarnessCanceled, tracking.HarnessCanceled},
		{-1, tracking.HarnessTimedOut, tracking.HarnessTimedOut},
	} {
		got := interactiveCompletion(tc.code, tc.stop)
		if got.Outcome != tc.want {
			t.Fatalf("completion for %d and %s: %+v", tc.code, tc.stop, got)
		}
		known := tc.want != tracking.HarnessStartFailed && tc.want != tracking.HarnessUncertain
		if (got.ExitCode != nil) != known || known && *got.ExitCode != tc.code {
			t.Fatalf("wrong exit evidence: %+v", got)
		}
	}
}
