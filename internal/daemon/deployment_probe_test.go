package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/harness"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
	"github.com/contribyard/shipit/internal/tracking"
)

func probeFixtureWorker(t *testing.T, f *resourceFixture, provider string) (*probeWorker, project.Identity) {
	t.Helper()
	identity, err := project.Discover(t.Context(), f.repo)
	resourceOK(t, err)
	_, err = f.local.EnsureProjectRepository(identity)
	resourceOK(t, err)
	settings := filepath.Join(t.TempDir(), "config.json")
	resourceOK(t, os.WriteFile(settings, []byte(`{"version":1,"roles":{"deployment-probe":{"harness":"codex","model":"fixture"}}}`), 0o600))
	ctx, cancel := context.WithCancel(t.Context())
	w := &probeWorker{resources: f.resources, cfg: Config{ConfigFile: settings, nativeCodexPath: provider},
		ctx: ctx, requests: new(sync.WaitGroup), active: make(map[tracking.RunID]context.CancelFunc)}
	t.Cleanup(func() {
		cancel()
		w.requests.Wait()
	})
	return w, identity
}

func probeFixtureResponse(t *testing.T, answer probeAnswer) string {
	t.Helper()
	body, err := json.Marshal(answer)
	resourceOK(t, err)
	text, err := json.Marshal(string(body))
	resourceOK(t, err)
	return codexFixtureStart +
		fmt.Sprintf("{\"type\":\"item.completed\",\"item\":{\"id\":\"answer\",\"type\":\"agent_message\",\"text\":%s}}\n", text) +
		codexFixtureComplete
}

func probeFixtureExecutable(t *testing.T, body string) string {
	t.Helper()
	adapter := codexFixture(t, body)
	inv, err := adapter.Invocation(harness.CodexRequest{Prompt: "fixture", Timeout: time.Second})
	resourceOK(t, err)
	return inv.Executable
}

func probeInput(commit string) probeAnswer {
	return probeAnswer{Revision: commit, Script: "#!/bin/sh\nprintf '%s\\n' '{\"state\":\"unknown\",\"evidence\":[\"fixture\"]}'\n",
		Sources: []string{"payload"}, Services: []string{"fixture"}, Environments: []string{"production"},
		Observations: []string{"payload is the commit fixture"}, Gaps: []string{"no live status"}}
}

func awaitProbeState(t *testing.T, w *probeWorker, owner project.ID, id tracking.RunID, state tracking.ProbeState) tracking.ProbeView {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		view, err := w.resources.local.ShowProbe(owner, id)
		resourceOK(t, err)
		if view.State == state {
			return view
		}
		if time.Now().After(deadline) || view.State == tracking.ProbeFailed && state != tracking.ProbeFailed {
			t.Fatalf("want state %s, got %+v", state, view)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestProbeCandidateSourceAndSyntax(t *testing.T) {
	f := newResourceFixture(t)
	w, identity := probeFixtureWorker(t, f, "")
	outside := filepath.Join(t.TempDir(), "secret")
	resourceOK(t, os.WriteFile(outside, []byte("must not open\n"), 0600))
	resourceOK(t, os.Symlink(outside, filepath.Join(f.repo, "linked")))
	fixtureGit(t, f.repo, "add", "--", "linked")
	fixtureGit(t, f.repo, "commit", "-m", "add linked path")
	commit := fixtureGit(t, f.repo, "rev-parse", "HEAD")
	run := tracking.ProbeRun{ProjectID: identity.ID, Commit: commit}
	check := func(input probeAnswer) (tracking.ProbeCandidate, error) {
		t.Helper()
		raw, err := json.Marshal(input)
		resourceOK(t, err)
		return w.checkCandidate(t.Context(), identity, run, string(raw))
	}
	input := probeInput(commit)
	candidate, err := check(input)
	resourceOK(t, err)
	if candidate.Sources[0].Blob != fixtureGit(t, f.repo, "rev-parse", "HEAD:payload") || candidate.Syntax != "passed" || candidate.Protocol != tracking.ProbeProtocol {
		t.Fatalf("unexpected candidate outcome: %+v", candidate)
	}
	for _, source := range []string{"../secret", outside, "linked", "missing", ":(glob)payload", "pay\x1bload"} {
		t.Run(source, func(t *testing.T) {
			input := probeInput(commit)
			input.Sources = []string{source}
			_, err := check(input)
			resourceError(t, err, errProbeEvidence)
		})
	}
	input.Sources = []string{"payload", "payload"}
	_, err = check(input)
	resourceError(t, err, errProbeEvidence)
	input = probeInput(strings.Repeat("f", 40))
	_, err = check(input)
	resourceError(t, err, errProbeEvidence)
	input = probeInput(commit)
	input.Script = "#!/bin/sh\nif then\n"
	candidate, err = check(input)
	resourceOK(t, err)
	if candidate.Script != input.Script || candidate.Syntax != "failed" {
		t.Fatalf("syntax failure lost the original script: %+v", candidate)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if probeSyntax(ctx, input.Script) != "unavailable" {
		t.Fatal("canceled syntax check represented as completed")
	}
	input.Script = "#!/bin/sh\nprintf '\x1b[31m'\n"
	_, err = check(input)
	resourceError(t, err, errProbeEvidence)
}

func TestProbeNativeCancellationAndExplicitRetry(t *testing.T) {
	f := newResourceFixture(t)
	started := filepath.Join(t.TempDir(), "started")
	exe := probeFixtureExecutable(t, "/bin/cat >/dev/null\nprintf 'start\\n' >> "+codexShellLiteral(started)+"\nexec /bin/sleep 60\n")
	w, identity := probeFixtureWorker(t, f, exe)
	_, err := w.cancel(identity.ID, "")
	resourceError(t, err, tracking.ErrInvalid)
	run, err := w.investigate(t.Context(), identity.ID)
	resourceOK(t, err)
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(started); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("synthetic native process never started")
		}
		time.Sleep(10 * time.Millisecond)
	}
	dup, err := w.investigate(t.Context(), identity.ID)
	resourceOK(t, err)
	if dup.ID != run.ID || dup.State != tracking.ProbeLaunching {
		t.Fatalf("inflight request produced a duplicate run: %+v", dup)
	}
	_, err = w.cancel(identity.ID, run.ID)
	resourceOK(t, err)
	w.requests.Wait()
	canceled := awaitProbeState(t, w, identity.ID, run.ID, tracking.ProbeCanceled)
	if canceled.NativeStop != "child-reaped-group-absent" {
		t.Fatalf("cancel did not record positive stop proof: %+v", canceled)
	}
	_, err = w.cancel(identity.ID, run.ID)
	resourceOK(t, err)
	resource, err := f.resources.Get(identity.ID, run.ID)
	resourceOK(t, err)
	if resource.State != tracking.ResourcesReleased {
		t.Fatalf("owned checkout not safely removed: %+v", resource)
	}
	launches, err := os.ReadFile(started)
	resourceOK(t, err)
	if string(launches) != "start\n" {
		t.Fatalf("expected one process, got %q", launches)
	}
	w.cfg.nativeCodexPath = filepath.Join(t.TempDir(), "unavailable-codex")
	retry, err := w.investigate(t.Context(), identity.ID)
	resourceOK(t, err)
	if retry.ID == run.ID {
		t.Fatal("explicit retry reused the canceled attempt")
	}
	failed := awaitProbeState(t, w, identity.ID, retry.ID, tracking.ProbeFailed)
	if !strings.Contains(failed.Reason, "roles.deployment-probe") {
		t.Fatalf("missing capability has no recovery action: %+v", failed)
	}
	_, err = w.cancel(identity.ID, retry.ID)
	resourceError(t, err, tracking.ErrConflict)
}

func TestProbeNativeProviderAndOwnershipFailures(t *testing.T) {
	f := newResourceFixture(t)
	input := probeInput(f.commit)
	for _, tc := range []struct {
		name, script, reason string
	}{
		{"exit", "exit 4\n", "exit_failed"},
		{"bad evidence", "printf '%s' " + codexShellLiteral(probeFixtureResponse(t, probeInput(strings.Repeat("d", 40)))) + "\n", "source-backed"},
		{"invalid syntax", "", "syntax validation"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.script == "" {
				bad := input
				bad.Script = "#!/bin/sh\nif then\n"
				tc.script = "printf '%s' " + codexShellLiteral(probeFixtureResponse(t, bad)) + "\n"
			}
			w, owner := probeFixtureWorker(t, f, probeFixtureExecutable(t, tc.script))
			run, err := w.investigate(t.Context(), owner.ID)
			resourceOK(t, err)
			view := awaitProbeState(t, w, owner.ID, run.ID, tracking.ProbeFailed)
			if !strings.Contains(view.Reason, tc.reason) || view.Token != "" {
				t.Fatalf("failed probe retained invalid acceptance authority: %+v", view)
			}
			if tc.name == "invalid syntax" && (view.Candidate == nil || view.Candidate.Syntax != "failed") {
				t.Fatalf("syntax failure did not retain candidate evidence: %+v", view)
			}
			w.requests.Wait()
		})
	}
	w, owner := probeFixtureWorker(t, f, probeFixtureExecutable(t, "exit 4\n"))
	cfg, err := config.Load(w.cfg.ConfigFile)
	resourceOK(t, err)
	run, _, err := f.local.Reservations(cfg).BeginProbe(owner.ID, config.Route{Harness: config.Codex}, f.commit)
	resourceOK(t, err)
	_, err = f.resources.acquireSource(t.Context(), owner, run.ID, f.commit, []string{"db:unrelated"})
	resourceError(t, err, tracking.ErrConflict)
	_, err = f.resources.acquireSource(t.Context(), owner, run.ID, f.commit, nil)
	resourceOK(t, err)
	_, err = f.local.UpdateProbe(owner.ID, run.ID, tracking.ProbePrepared, tracking.ProbeLaunching, "", nil, "")
	resourceOK(t, err)
	_, err = f.resources.Release(t.Context(), owner.ID, run.ID)
	resourceError(t, err, tracking.ErrConflict)
	resourceOK(t, f.local.RecoverProbes(t.Context(), w.cleanup))
	if _, err := w.cancel(owner.ID, run.ID); !errors.Is(err, tracking.ErrConflict) {
		t.Fatalf("cancellation inferred process stop after restart: %v", err)
	}
}

func TestProbeNativeUncertaintyKeepsCheckoutAndCapacity(t *testing.T) {
	f := newResourceFixture(t)
	childPath := filepath.Join(t.TempDir(), "child")
	worker, identity := probeFixtureWorker(t, f, probeFixtureExecutable(t,
		"/bin/sleep 5 </dev/null >/dev/null 2>&1 &\nprintf '%s\\n' \"$!\" > "+codexShellLiteral(childPath)+"\nexit 0\n"))
	run, err := worker.investigate(t.Context(), identity.ID)
	resourceOK(t, err)
	view := awaitProbeState(t, worker, identity.ID, run.ID, tracking.ProbeUncertain)
	if view.NativeStop != "" || !strings.Contains(view.Reason, "held") {
		t.Fatalf("live descendant was represented as stopped: %+v", view)
	}
	raw, err := os.ReadFile(childPath)
	resourceOK(t, err)
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	resourceOK(t, err)
	child, err := os.FindProcess(pid)
	resourceOK(t, err)
	_ = child.Kill()
	worker.requests.Wait()
	resource, err := f.resources.Get(identity.ID, run.ID)
	resourceOK(t, err)
	if resource.State != tracking.ResourcesReady {
		t.Fatalf("uncertain run released its workspace: %+v", resource)
	}
	err = f.local.RecoverProbes(t.Context(), worker.cleanup)
	resourceOK(t, err)
	replay, err := worker.investigate(t.Context(), identity.ID)
	resourceOK(t, err)
	if replay.State != tracking.ProbeUncertain || replay.ID != run.ID {
		t.Fatalf("replayed uncertain native launch: %+v", replay)
	}
}

func TestProbePrerequisitesAndReservedOwnership(t *testing.T) {
	f := newResourceFixture(t)
	w, identity := probeFixtureWorker(t, f, probeFixtureExecutable(t, "exit 0\n"))
	local := f.local
	_, err := w.cancel(identity.ID, tracking.RunID("run_"+strings.Repeat("d", 32)))
	resourceError(t, err, tracking.ErrNotFound)
	original := w.cfg.ConfigFile
	w.cfg.ConfigFile = filepath.Join(t.TempDir(), "missing-settings.json")
	_, err = w.investigate(t.Context(), identity.ID)
	resourceError(t, err, ErrProbeRoute)
	resourceOK(t, os.WriteFile(w.cfg.ConfigFile, []byte("malformed"), 0600))
	_, err = w.investigate(t.Context(), identity.ID)
	resourceError(t, err, ErrProbeRoute)
	w.cfg.ConfigFile = original
	raw := []byte(`{"version":1,"global_concurrency":1,"roles":{"deployment-probe":{"harness":"codex"}}}`)
	resourceOK(t, os.WriteFile(original, raw, 0600))
	settings, err := config.Load(original)
	resourceOK(t, err)
	taskRun := f.run(t, "occupy capacity")
	_, err = w.investigate(t.Context(), identity.ID)
	resourceError(t, err, tracking.ErrReservationCapacity)
	args, err := json.Marshal(probeRequest{ProjectID: identity.ID})
	resourceOK(t, err)
	if _, code := w.dispatch(t.Context(), request{Method: probeInvestigate, Params: args}); code != codeProbeCapacity {
		t.Fatalf("missing project probe capacity receipt: %s", code)
	}
	_, err = local.Reservations(settings).Release(identity.ID, taskRun.ClaimID, 1, "fixture")
	resourceOK(t, err)
	_, err = w.investigate(t.Context(), project.ID(strings.Repeat("f", 64)))
	resourceError(t, err, ErrProbeSource)
	args, err = json.Marshal(probeRequest{ProjectID: project.ID(strings.Repeat("f", 64))})
	resourceOK(t, err)
	if _, code := w.dispatch(t.Context(), request{Method: probeInvestigate, Params: args}); code != codeProbeSource {
		t.Fatalf("missing unbound project source receipt: %s", code)
	}
	invalidOwner := request{Method: probeShow, Params: []byte(`{"project_id":"malformed"}`)}
	if _, code := w.dispatch(t.Context(), invalidOwner); code != codeInvalidInput {
		t.Fatalf("malformed probe owner accepted: %s", code)
	}
	unknownRun := tracking.RunID("run_" + strings.Repeat("f", 32))
	body, err := json.Marshal(probeRequest{ProjectID: identity.ID, ID: unknownRun})
	resourceOK(t, err)
	if _, code := w.dispatch(t.Context(), request{Method: probeInvestigate, Params: body}); code != codeInvalidInput {
		t.Fatalf("investigation accepted a client-selected native run: %s", code)
	}
	resourceError(t, w.checkProbeCheckout(t.Context(), tracking.ProbeRun{ProjectID: identity.ID, ID: unknownRun}), tracking.ErrNotFound)
}

func TestProbeCandidateRejectsKnownCredential(t *testing.T) {
	f := newResourceFixture(t)
	w, owner := probeFixtureWorker(t, f, "")
	const env = "SHIPIT_BUILD_TOKEN_PROBE_FIXTURE"
	const secret = "probe-sensitive-fixture"
	t.Setenv(env, secret)
	settings := fmt.Sprintf(`{"version":1,"projects":{%q:{"build_scm":{"repository":{"owner":"fixture","name":"example","id":7},"base_branch":"main","author_id":8,"token_env":%q}}}}`, owner.ID, env)
	resourceOK(t, os.WriteFile(w.cfg.ConfigFile, []byte(settings), 0600))
	without := tracking.ProbeCandidate{Script: "#!/bin/sh\n", Sources: []tracking.ProbeSource{{Path: "payload"}}, Gaps: []string{"known missing environment"}}
	without.GapRequirements = []tracking.ProbeGapRequirement{{Gap: "worker scope", Service: "worker", Environment: "prod"}}
	if w.containsProbeSecret(owner.ID, without) {
		t.Fatal("credential guard rejected unrelated evidence")
	}
	for _, candidate := range []tracking.ProbeCandidate{
		{Script: "#!/bin/sh\n# " + secret},
		{Sources: []tracking.ProbeSource{{Path: secret}}},
		{Observations: []string{secret}},
		{GapRequirements: []tracking.ProbeGapRequirement{{Gap: secret}}},
		{GapRequirements: []tracking.ProbeGapRequirement{{Service: secret}}},
		{GapRequirements: []tracking.ProbeGapRequirement{{Environment: secret}}},
		{GapRequirements: []tracking.ProbeGapRequirement{{Gap: "worker scope", Service: "worker", Environment: "prod"}, {Gap: secret}}},
	} {
		if !w.containsProbeSecret(owner.ID, candidate) {
			t.Fatal("known credential was permitted in candidate evidence")
		}
	}
	resourceOK(t, os.WriteFile(w.cfg.ConfigFile, []byte("broken"), 0600))
	if !w.containsProbeSecret(owner.ID, without) {
		t.Fatal("unavailable credential check permitted proposal")
	}
}

func TestProbeNativeCannotPublishDirtyOrMissingPrimaryEvidence(t *testing.T) {
	f := newResourceFixture(t)
	complete := probeFixtureResponse(t, probeInput(f.commit))
	for _, tc := range []struct {
		name, commands, reason string
	}{
		{"no response", "printf '%s' " + codexShellLiteral(codexFixtureStart+codexFixtureComplete) + "\n", "verified primary result"},
		{"changed checkout", "printf 'changed original fixture' > payload\nprintf '%s' " + codexShellLiteral(complete) + "\n", "clean pinned source"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, owner := probeFixtureWorker(t, f, probeFixtureExecutable(t, tc.commands))
			run, err := w.investigate(t.Context(), owner.ID)
			resourceOK(t, err)
			view := awaitProbeState(t, w, owner.ID, run.ID, tracking.ProbeFailed)
			w.requests.Wait()
			if !strings.Contains(view.Reason, tc.reason) || view.Candidate != nil {
				t.Fatalf("invalid evidence escaped: %+v", view)
			}
			if tc.name == "changed checkout" {
				owned, err := f.resources.Get(owner.ID, run.ID)
				resourceOK(t, err)
				actual, err := os.ReadFile(filepath.Join(owned.Worktree, "payload"))
				resourceOK(t, err)
				if owned.State != tracking.ResourcesReady || string(actual) != "changed original fixture" {
					t.Fatalf("cleanup removed unattributed changed files: %s / %+v", actual, owned)
				}
			}
		})
	}
}

func TestProbeGracefulDaemonStopDoesNotRelaunch(t *testing.T) {
	f := newResourceFixture(t)
	started := filepath.Join(t.TempDir(), "started")
	w, owner := probeFixtureWorker(t, f, probeFixtureExecutable(t,
		"/bin/cat >/dev/null\nprintf 'launch' > "+codexShellLiteral(started)+"\nexec /bin/sleep 60\n"))
	ctx, shutdown := context.WithCancel(t.Context())
	defer shutdown()
	w.ctx = ctx
	run, err := w.investigate(t.Context(), owner.ID)
	resourceOK(t, err)
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(started); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("native fixture never started")
		}
		time.Sleep(10 * time.Millisecond)
	}
	shutdown()
	w.requests.Wait()
	view := awaitProbeState(t, w, owner.ID, run.ID, tracking.ProbeInterrupted)
	if view.NativeStop != "child-reaped-group-absent" {
		t.Fatalf("graceful shutdown discarded process evidence: %+v", view)
	}
	resourceOK(t, f.local.RecoverProbes(t.Context(), w.cleanup))
	data, err := os.ReadFile(started)
	resourceOK(t, err)
	if string(data) != "launch" {
		t.Fatalf("recovery restarted native execution: %q", data)
	}
}

func TestProbePreparationAndStartFaultsRetainLifecycle(t *testing.T) {
	f := newResourceFixture(t)
	exe := probeFixtureExecutable(t, "exit 0\n")
	w, owner := probeFixtureWorker(t, f, exe)
	cfg, err := config.Load(w.cfg.ConfigFile)
	resourceOK(t, err)
	route := config.Route{Harness: config.Codex}
	run, _, err := f.local.Reservations(cfg).BeginProbe(owner.ID, route, f.commit)
	resourceOK(t, err)
	broken := owner
	broken.CommonDir = filepath.Join(t.TempDir(), "unavailable")
	w.execute(t.Context(), broken, run)
	view := awaitProbeState(t, w, owner.ID, run.ID, tracking.ProbeFailed)
	if !strings.Contains(view.Reason, "owned checkout") || view.NativeStop != "" {
		t.Fatalf("missing source was reported as launched: %+v", view)
	}
	// A fault while persisting local completion must never start another run.
	w.execute(t.Context(), broken, run)
	// The executable disappears after successful capability discovery but
	// before the independently fenced native process can actually start.
	body, err := os.ReadFile(exe)
	resourceOK(t, err)
	removed := strings.Replace(string(body), "CODEX_HELP\n    exit ;;", "CODEX_HELP\n    /bin/rm -- \"$0\"\n    exit ;;", 1)
	if removed == string(body) {
		t.Fatal("fixture could not introduce the test start fault")
	}
	resourceOK(t, os.WriteFile(exe, []byte(removed), 0700))
	next, err := w.investigate(t.Context(), owner.ID)
	resourceOK(t, err)
	failed := awaitProbeState(t, w, owner.ID, next.ID, tracking.ProbeFailed)
	w.requests.Wait()
	if failed.NativeStop != "start-failed" || !strings.Contains(failed.Reason, "could not start") {
		t.Fatalf("start failure did not preserve the positive never-started proof: %+v", failed)
	}
	resourceOK(t, f.db.Write([]store.Change{{Namespace: "deployment.probe.heads", Key: string(owner.ID), Value: []byte("bad")}},
		[]store.NewEvent{{Namespace: "fixture", Data: []byte("invalid probe head")}}))
	_, err = w.investigate(t.Context(), owner.ID)
	resourceError(t, err, store.ErrCorrupt)
}

func TestProbeLaunchFencesRunAuthorityAndOwnedWorkspace(t *testing.T) {
	f := newResourceFixture(t)
	w, owner := probeFixtureWorker(t, f, "")
	cfg, err := config.Load(w.cfg.ConfigFile)
	resourceOK(t, err)
	run, _, err := f.local.Reservations(cfg).BeginProbe(owner.ID, config.Route{Harness: config.Codex}, f.commit)
	resourceOK(t, err)
	_, err = f.resources.acquireSource(t.Context(), owner, run.ID, run.Commit, nil)
	resourceOK(t, err)

	check := func(callback func(context.Context, workspace) error) error {
		return w.withProbeCheckout(t.Context(), run, callback)
	}
	err = check(func(ctx context.Context, work workspace) error {
		invocation := harness.Invocation{}
		var pipes harnessPipes
		defer pipes.close()
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		_, _, err := w.startProbeNative(canceled, &run, work, invocation, &pipes)
		return err
	})
	resourceError(t, err, context.Canceled)
	_, err = f.local.UpdateProbe(owner.ID, run.ID, tracking.ProbePrepared, tracking.ProbeCanceled, "operator canceled", nil, "")
	resourceOK(t, err)
	err = check(func(ctx context.Context, work workspace) error {
		invocation := harness.Invocation{}
		var pipes harnessPipes
		defer pipes.close()
		native, _, err := w.startProbeNative(ctx, &run, work, invocation, &pipes)
		if native != nil {
			native.cancel()
		}
		return err
	})
	resourceError(t, err, tracking.ErrConflict)

	owned, err := f.resources.Get(owner.ID, run.ID)
	resourceOK(t, err)
	resourceOK(t, os.WriteFile(filepath.Join(owned.Directory, workspaceMarker), []byte("tampered"), 0600))
	err = w.checkProbeCheckout(t.Context(), run)
	resourceError(t, err, ErrWorkspaceOwnership)
}

func TestProbeDaemonStartupReportsCorruptionOrCancellation(t *testing.T) {
	for _, corrupt := range []bool{false, true} {
		name := "canceled"
		if corrupt {
			name = "corrupt"
		}
		t.Run(name, func(t *testing.T) {
			root, err := os.MkdirTemp("/tmp", "shipit-probe-startup-")
			resourceOK(t, err)
			t.Cleanup(func() { resourceOK(t, os.RemoveAll(root)) })
			root, err = filepath.EvalSymlinks(root)
			resourceOK(t, err)
			data, runtime := filepath.Join(root, "data"), filepath.Join(root, "run")
			resourceOK(t, os.Mkdir(data, 0700))
			if corrupt {
				db, err := store.Open(filepath.Join(data, dbName))
				resourceOK(t, err)
				resourceOK(t, db.Write([]store.Change{{Namespace: "deployment.probe.heads", Key: strings.Repeat("a", 64), Value: []byte("bad")}},
					[]store.NewEvent{{Namespace: "fixture", Data: []byte("corrupt probe journal")}}))
				resourceOK(t, db.Close())
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			err = run(ctx, Config{DataDir: data, RuntimeDir: runtime, OnReady: func(context.Context) error {
				t.Error("daemon marked probe recovery as ready")
				return nil
			}}, func(network string, addr *net.UnixAddr) (*net.UnixListener, error) {
				listener, err := net.ListenUnix(network, addr)
				if !corrupt {
					cancel()
				}
				return listener, err
			})
			if corrupt {
				resourceError(t, err, tracking.ErrNotFound)
				if !strings.Contains(err.Error(), "reconcile deployment probes") {
					t.Fatalf("corrupt project setup had no startup diagnostic: %v", err)
				}
			} else {
				resourceOK(t, err)
			}
		})
	}
}

func TestProbeCleanupCancellationPreventsDaemonReadiness(t *testing.T) {
	f := newResourceFixture(t)
	w, identity := probeFixtureWorker(t, f, "")
	cfg, err := config.Load(w.cfg.ConfigFile)
	resourceOK(t, err)
	run, created, err := f.local.Reservations(cfg).BeginProbe(identity.ID, config.Route{Harness: config.Codex}, f.commit)
	resourceOK(t, err)
	if !created {
		t.Fatal("fixture did not create an owned probe run")
	}
	owned, err := f.resources.acquireSource(t.Context(), identity, run.ID, f.commit, nil)
	resourceOK(t, err)
	_, err = f.local.UpdateProbe(identity.ID, run.ID, tracking.ProbePrepared, tracking.ProbeCanceled, "fixture stopped", nil, "")
	resourceOK(t, err)

	runtime, err := os.MkdirTemp("/tmp", "shipit-probe-ready-")
	resourceOK(t, err)
	t.Cleanup(func() { resourceOK(t, os.RemoveAll(runtime)) })
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: filepath.Join(runtime, "socket"), Net: "unix"})
	resourceOK(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	recovery := tracking.NewLocal(f.db, func() time.Time {
		// Resource removal journals its first mutation after startup begins.
		// Cancellation here races readiness after cleanup has already started.
		stop()
		return time.Date(2026, 8, 4, 15, 0, 0, 0, time.UTC)
	})
	resources, err := NewResources(recovery, f.data)
	resourceOK(t, err)
	resourceOK(t, serve(ctx, listener, resources, Config{OnReady: func(context.Context) error {
		t.Error("daemon reported readiness after probe cleanup canceled startup")
		return nil
	}}, f.db))
	if ctx.Err() != context.Canceled {
		t.Fatal("startup did not reach the owned workspace cleanup")
	}
	record, err := recovery.GetRunResources(identity.ID, run.ID)
	resourceOK(t, err)
	if record.State != tracking.ResourcesReleased {
		t.Fatalf("already-started owned cleanup was interrupted without a receipt: %+v", record)
	}
	_, err = os.Stat(owned.Worktree)
	resourceError(t, err, os.ErrNotExist)
}
