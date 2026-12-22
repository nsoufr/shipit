package daemon

import (
	"slices"
	"testing"

	"github.com/contribyard/shipit/internal/config"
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
