package daemon

import (
	"context"
	"os"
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
