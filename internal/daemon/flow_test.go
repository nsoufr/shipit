package daemon

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/flow"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
	"github.com/contribyard/shipit/internal/tracking"
)

func TestFlowWorkerPausesWithoutAClient(t *testing.T) {
	f := newResourceFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	identity, err := project.Discover(ctx, f.repo)
	resourceOK(t, err)
	_, err = f.local.EnsureProjectRepository(identity)
	resourceOK(t, err)
	path := filepath.Join(f.repo, flow.RepositoryFile)
	body := []byte(`{"phases":[{"name":"backlog"}],"done":"backlog"}`)
	resourceOK(t, os.WriteFile(path, body, 0600))
	view, err := resolveFlow(ctx, f.local, "", f.owner, "")
	resourceOK(t, err)
	accepted, err := resolveFlow(ctx, f.local, "", f.owner, view.Repository.Digest)
	resourceOK(t, err)
	if !accepted.PhaseTrusted("backlog") {
		t.Fatalf("accepted phase ineligible: %+v", accepted)
	}
	resourceOK(t, os.Remove(path))
	done := make(chan struct{})
	go func() {
		defer close(done)
		loopFlows(ctx, f.local, time.Millisecond)
	}()
	defer func() { cancel(); <-done }()
	deadline := time.NewTimer(4 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for {
		current, err := f.local.CurrentFlow(tracking.FlowView{ProjectID: f.owner})
		resourceOK(t, err)
		if slices.Equal(current.Paused, []string{"backlog"}) && !current.PhaseTrusted("backlog") {
			break
		}
		select {
		case <-deadline.C:
			t.Fatal("repository removal was not observed without a client")
		case <-tick.C:
		}
	}
	cancel()
	<-done
	resourceOK(t, os.Rename(f.repo, f.repo+"-moved"))
	missing, err := resolveFlow(t.Context(), f.local, "", f.owner, "")
	resourceOK(t, err)
	if missing.Problem == "" || !slices.Equal(missing.Paused, []string{"backlog"}) {
		t.Fatalf("missing worktree lost the pause: %+v", missing)
	}
	resourceOK(t, os.Rename(f.repo+"-moved", f.repo))
	resourceOK(t, os.WriteFile(path, body, 0600))
	restored, err := resolveFlow(t.Context(), f.local, "", f.owner, "")
	resourceOK(t, err)
	if restored.PhaseTrusted("backlog") {
		t.Fatal("restoring bytes bypassed acceptance")
	}
	_, err = resolveFlow(ctx, f.local, "", f.owner, "")
	resourceError(t, err, context.Canceled)
}

func TestFlowRequestRefusesInvalidAcceptance(t *testing.T) {
	f := newResourceFixture(t)
	for _, req := range []request{
		{Method: flowAccept, Params: []byte(`{"project_id":"` + string(f.owner) + `","digest":"wrong"}`)},
		{Method: flowShow, Params: []byte(`{"project_id":"` + string(f.owner) + `","digest":"unexpected"}`)},
	} {
		_, code := dispatchFlow(t.Context(), f.local, "", req)
		if code != codeInvalidInput {
			t.Fatalf("%s: %s", req.Method, code)
		}
	}
	path := filepath.Join(f.data, "invalid-config.json")
	resourceOK(t, os.WriteFile(path, []byte("{}"), 0600))
	_, err := resolveFlow(t.Context(), f.local, path, f.owner, "")
	resourceError(t, err, tracking.ErrInvalid)
	_, err = resolveFlow(t.Context(), f.local, "", "bad", "")
	resourceError(t, err, tracking.ErrInvalid)
}

func TestFlowReadFailsClosedOnDamagedState(t *testing.T) {
	f := newResourceFixture(t)
	write := func(namespace string, data []byte) {
		t.Helper()
		resourceOK(t, f.db.WriteIf(nil,
			[]store.Change{{Namespace: namespace, Key: string(f.owner), Value: data}},
			[]store.NewEvent{{Namespace: "fixture", Data: []byte("injected state")}}))
	}
	view := []byte(`{"project_id":"` + string(f.owner) + `","phase":"backlog","after":""}`)
	cfg := Config{ConfigFile: filepath.Join(f.data, "config.json")}
	resourceOK(t, os.WriteFile(cfg.ConfigFile, []byte("{}"), 0600))
	for method, params := range map[string][]byte{
		overviewMethod: view,
		taskCreate:     []byte(`{"project_id":"` + string(f.owner) + `","title":"Fixture"}`),
	} {
		if _, code := dispatchTracking(t.Context(), f.local, request{Method: method, Params: params}, cfg); code != "" {
			t.Fatalf("bad configuration blocked local %s: %s", method, code)
		}
	}
	write("project.repositories", []byte("/unrelated/git"))
	_, err := resolveFlow(t.Context(), f.local, "", f.owner, "")
	resourceError(t, err, store.ErrCorrupt)
	write("project.flow.acceptance", []byte("{}"))
	_, err = resolveFlow(t.Context(), f.local, "", f.owner, "")
	resourceError(t, err, store.ErrCorrupt)
	_, code := dispatchTracking(t.Context(), f.local, request{Method: overviewMethod, Params: view})
	if code != codeCorruptStore {
		t.Fatalf("invalid acceptance permitted overview: %s", code)
	}
}

func TestCorrectionMissingWorktreeIsNotContentChange(t *testing.T) {
	f := newResourceFixture(t)
	identity, err := project.Discover(t.Context(), f.repo)
	resourceOK(t, err)
	_, err = f.local.EnsureProjectRepository(identity)
	resourceOK(t, err)
	resourceOK(t, os.WriteFile(filepath.Join(f.repo, flow.RepositoryFile), []byte(`{"phases":[{"name":"backlog"}],"done":"backlog"}`), 0600))
	view, err := resolveFlow(t.Context(), f.local, "", f.owner, "")
	resourceOK(t, err)
	_, err = resolveFlow(t.Context(), f.local, "", f.owner, view.Repository.Digest)
	resourceOK(t, err)
	resourceOK(t, os.Rename(f.repo, f.repo+"-moved"))
	missing, err := resolveFlow(t.Context(), f.local, "", f.owner, "")
	resourceOK(t, err)
	if missing.Problem == "" || len(missing.Paused) != 0 {
		t.Fatalf("missing worktree treated as changed content: %+v", missing)
	}
}

func TestCorrectionTransientObservationRetainsWorkers(t *testing.T) {
	f := newResourceFixture(t)
	identity, err := project.Discover(t.Context(), f.repo)
	resourceOK(t, err)
	_, err = f.local.EnsureProjectRepository(identity)
	resourceOK(t, err)
	dir := t.TempDir()
	configFile := filepath.Join(dir, "config.json")
	w := autopilotWorker{Config{ConfigFile: configFile}, &Runner{resources: f.resources}}
	cfg := []byte(`{"version":1,"flows":{"fixture":{"phases":[{"name":"intake","skills":{"inspect":"SKILL.md"},"autopilot":{"skill":"inspect","harness":"codex","script":"worker","default":"on"},"watchers":[{"script":"worker","interval":"10s"}]}],"done":"intake"}},"projects":{"` + string(f.owner) + `":{"flow":"fixture"}}}`)
	script := filepath.Join(dir, "worker")
	resourceOK(t, os.WriteFile(configFile, cfg, 0600))
	resourceOK(t, os.WriteFile(script, []byte("#!/bin/sh\nexit 0\n"), 0600))
	resourceOK(t, os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("Synthetic skill"), 0600))
	view, err := resolveFlow(t.Context(), f.local, configFile, f.owner, "")
	resourceOK(t, err)
	_, err = f.local.CreateFlowTask(view, tracking.NewTask{Title: "Watch this card"})
	resourceOK(t, err)
	scripts := w.desiredScripts(t.Context())
	watchers := w.desiredWatchers(t.Context())
	if len(scripts) != 1 || len(watchers) != 1 {
		t.Fatal("fixture did not select a script and a watcher")
	}
	verify := func() {
		t.Helper()
		if len(w.desiredScripts(t.Context(), scripts)) != 1 || len(w.desiredWatchers(t.Context(), watchers)) != 1 {
			t.Fatal("a transient observation cleared the last known desired state")
		}
	}
	resourceOK(t, os.WriteFile(configFile, []byte("invalid config"), 0600))
	verify()
	resourceOK(t, os.WriteFile(configFile, cfg, 0600))
	resourceOK(t, os.Rename(f.repo, f.repo+"-unavailable"))
	verify()
	resourceOK(t, os.Rename(f.repo+"-unavailable", f.repo))
	resourceOK(t, os.Remove(script))
	verify()
	for _, namespace := range []string{"project.execution", "project.flow.acceptance"} {
		original, err := f.db.Get(namespace, string(f.owner))
		resourceOK(t, err)
		resourceOK(t, f.db.Write([]store.Change{{Namespace: namespace, Key: string(f.owner), Value: []byte("broken")}}, []store.NewEvent{{Namespace: "fixture"}}))
		verify()
		resourceOK(t, f.db.Write([]store.Change{{Namespace: namespace, Key: string(f.owner), Value: original, Delete: original == nil}}, []store.NewEvent{{Namespace: "fixture"}}))
	}
	realGit, err := exec.LookPath("git")
	resourceOK(t, err)
	bin := t.TempDir()
	listed := filepath.Join(bin, "listed")
	shim := "#!/bin/sh\nif [ \"$1 $2\" = \"worktree list\" ]; then\n"
	shim += "  test ! -e " + codexShellLiteral(listed) + " || exit 1\n  : > " + codexShellLiteral(listed) + "\nfi\n"
	shim += "exec " + codexShellLiteral(realGit) + " \"$@\"\n"
	resourceOK(t, os.WriteFile(filepath.Join(bin, "git"), []byte(shim), 0700))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	if len(w.desiredWatchers(t.Context(), watchers)) != 1 {
		t.Fatal("a failed second worktree listing discarded the watcher")
	}

	_, err = f.local.PauseProjectExecution(f.owner, 1, "operator")
	resourceOK(t, err)
	if len(w.desiredScripts(t.Context(), scripts)) != 0 || len(w.desiredWatchers(t.Context(), watchers)) != 0 {
		t.Fatal("an observed project pause must stop workers")
	}
}

func TestCorrectionRepositoryObservationDoesNotPauseWhenUnreadable(t *testing.T) {
	f := newResourceFixture(t)
	identity, err := project.Discover(t.Context(), f.repo)
	resourceOK(t, err)
	_, err = f.local.EnsureProjectRepository(identity)
	resourceOK(t, err)
	filename := filepath.Join(f.repo, flow.RepositoryFile)
	resourceOK(t, os.WriteFile(filename, []byte(`{"phases":[{"name":"backlog"}],"done":"backlog"}`), 0600))
	view, err := resolveFlow(t.Context(), f.local, "", f.owner, "")
	resourceOK(t, err)
	view, err = resolveFlow(t.Context(), f.local, "", f.owner, view.Repository.Digest)
	resourceOK(t, err)
	resourceOK(t, os.Chmod(filename, 0))
	unavailable, err := resolveFlow(t.Context(), f.local, "", f.owner, "")
	resourceOK(t, err)
	if !unavailable.ObservationUnavailable || len(unavailable.Paused) != 0 {
		t.Fatalf("read failure persisted a trust pause: %+v", unavailable)
	}
	_, err = resolveFlow(t.Context(), f.local, "", f.owner, view.AcceptedDigest)
	resourceError(t, err, tracking.ErrConflict)
}
