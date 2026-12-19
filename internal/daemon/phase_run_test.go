package daemon

import (
	"encoding/json"
	"encoding/json/jsontext"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/tracking"
)

func TestPhaseRunRPCValidatesAndAttachesCard(t *testing.T) {
	f := newResourceFixture(t)
	tree, err := project.DiscoverWorktree(t.Context(), f.repo)
	resourceOK(t, err)
	_, err = f.local.EnsureProjectRepository(tree.Identity)
	resourceOK(t, err)
	cfg := filepath.Join(t.TempDir(), "config.json")
	prompt := filepath.Join(t.TempDir(), "prompt")
	synthetic := nativeFixturePath(t, autopilotCodexProbe+"cat > "+codexShellLiteral(prompt)+"\nprintf '%s' "+codexShellLiteral(autopilotCodexOutput("fixture"))+"\n")
	runner, err := NewRunner(f.resources)
	resourceOK(t, err)
	var pending sync.WaitGroup
	s := phaseRuns{worker: autopilotWorker{Config{ConfigFile: cfg, nativeCodexPath: synthetic}, runner}, ctx: t.Context(), active: &pending}
	defer pending.Wait()
	_, code := s.dispatch(t.Context(), request{Params: jsontext.Value(fmt.Sprintf(`{"project_id":%q,"phase":"intake","input":"[]"}`, f.owner))})
	if code != codeInvalidInput {
		t.Fatalf("invalid raw input: %q", code)
	}
	p := phaseRunRequest{ProjectID: f.owner, Phase: "intake", Input: `{"issue":"synthetic-53-card"}`}
	resourceOK(t, os.WriteFile(cfg, []byte("invalid"), 0600))
	if _, err := s.admit(p); err == nil {
		t.Fatal("invalid configuration admitted a run")
	}
	resourceOK(t, os.WriteFile(filepath.Join(filepath.Dir(cfg), "SKILL.md"), []byte("---\nname: inspect\ndescription: Synthetic skill\n---\nRead the input.\n"), 0600))
	resourceOK(t, os.WriteFile(filepath.Join(filepath.Dir(cfg), "script"), []byte("#!/bin/sh\nexit 0\n"), 0600))
	resourceOK(t, os.WriteFile(cfg, []byte(fmt.Sprintf(`{"version":1,"flows":{"fixture":{"phases":[{"name":"intake","skills":{"inspect":"SKILL.md"},"autopilot":{"skill":"inspect","harness":"codex","script":"script","default":"on"}}],"done":"intake"}},"projects":{%q:{"flow":"fixture"}}}`, f.owner)), 0600))
	if _, err := s.admit(phaseRunRequest{ProjectID: project.ID(strings.Repeat("a", 64)), Phase: p.Phase, Input: p.Input}); err == nil {
		t.Fatal("unknown project admitted a run")
	}
	view, err := resolveFlow(t.Context(), f.local, cfg, f.owner, "")
	resourceOK(t, err)
	task, err := f.local.CreateFlowTask(view, tracking.NewTask{Title: "Fixture card"})
	resourceOK(t, err)
	p.TaskID = task.ID
	claim, _, err := f.local.ReserveScriptRun(view, p.Phase, "")
	resourceOK(t, err)
	params, err := json.Marshal(p)
	resourceOK(t, err)
	result, code := s.dispatch(t.Context(), request{Params: jsontext.Value(params)})
	if code != codePhaseCapacity || result != nil {
		t.Fatalf("occupied phase returned %q and %+v", code, result)
	}
	settings, err := config.Load(cfg)
	resourceOK(t, err)
	_, err = f.local.Reservations(settings).Release(f.owner, claim.ID, claim.Revision, "fixture")
	resourceOK(t, err)
	receipt, err := s.admit(p)
	resourceOK(t, err)
	pending.Wait()
	run, err := f.local.GetRun(f.owner, receipt.RunID)
	resourceOK(t, err)
	current, err := f.local.GetTask(f.owner, task.ID)
	resourceOK(t, err)
	body, err := os.ReadFile(prompt)
	resourceOK(t, err)
	items, err := f.local.ListInboxEntries(f.owner, tracking.InboxFilter{}, tracking.PageRequest{})
	resourceOK(t, err)
	if run.TaskID != task.ID || current.Status != tracking.StatusFailed || len(items.Items) != 1 || items.Items[0].TaskID != task.ID ||
		!strings.Contains(string(body), p.Input) || !strings.Contains(string(body), string(task.ID)) {
		t.Fatalf("attached input, failure and notice not correlated: %+v %+v %+v %q", run, current, items, body)
	}
}
