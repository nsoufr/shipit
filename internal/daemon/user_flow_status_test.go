package daemon

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestUserFlowWatcherRemovalDiagnostic(t *testing.T) {
	f := newResourceFixture(t)
	file := filepath.Join(f.data, "config.json")
	cfg := `{"version":1,"flows":{"custom":{"phases":[{"name":"qa","statuses":["queued","review","complete"],"watchers":[{"script":"worker","interval":"10s","statuses":["review"]}]}],"done":"qa"}},"projects":{"` + string(f.owner) + `":{"flow":"custom"}}}`
	resourceOK(t, os.WriteFile(filepath.Join(f.data, "worker"), []byte("#!/bin/sh\nexit 0\n"), 0700))
	resourceOK(t, os.WriteFile(file, []byte(cfg), 0600))
	v, err := resolveFlow(t.Context(), f.local, file, f.owner, "")
	resourceOK(t, err)
	if v.Problem != "" {
		t.Fatal(v.Problem)
	}
	resourceOK(t, os.WriteFile(file, []byte(strings.Replace(cfg, `"queued","review","complete"`, `"queued","complete"`, 1)), 0600))
	v, err = resolveFlow(t.Context(), f.local, file, f.owner, "")
	resourceOK(t, err)
	if !v.Definition.AllowsStatus("qa", "review") {
		t.Fatal("lost valid declaration")
	}
	if !strings.Contains(v.Problem, "qa") || !strings.Contains(v.Problem, "review") || !strings.Contains(v.Problem, "watcher") {
		t.Fatalf("removal diagnostic = %q, want phase qa, status review, and watcher reference", v.Problem)
	}
}

func TestUserFlowImplicitStatusRecoveryAfterRestart(t *testing.T) {
	f := newResourceFixture(t)
	file := filepath.Join(f.data, "config.json")
	cfg := `{"version":1,"flows":{"custom":{"phases":[{"name":"intake","watchers":[{"script":"worker","interval":"10s","statuses":["waiting_for_user"]}]}],"done":"intake"}},"projects":{"` + string(f.owner) + `":{"flow":"custom"}}}`
	resourceOK(t, os.WriteFile(filepath.Join(f.data, "worker"), []byte("#!/bin/sh\nexit 0\n"), 0700))
	resourceOK(t, os.WriteFile(file, []byte(cfg), 0600))
	v, err := resolveFlow(t.Context(), f.local, file, f.owner, "")
	resourceOK(t, err)
	if v.Name != "custom" || v.Problem != "" {
		t.Fatal(v)
	}
	resourceOK(t, os.WriteFile(file, []byte(strings.Replace(cfg, `"watchers":`, `"statuses":["queued","complete"],"watchers":`, 1)), 0600))
	f.reopen(t)
	v, err = resolveFlow(t.Context(), f.local, file, f.owner, "")
	resourceOK(t, err)
	if !v.Definition.AllowsStatus("intake", "waiting_for_user") {
		t.Fatalf("prior intake phase lost on rejected first edit: source=%s phases=%v diagnostic=%q", v.Source, v.Definition.Names(), v.Problem)
	}
}
