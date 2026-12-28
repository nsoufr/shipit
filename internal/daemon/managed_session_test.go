package daemon

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/harness"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/sessionhost"
	"github.com/contribyard/shipit/internal/tracking"
)

func TestManagedCodexUsesInteractiveCommand(t *testing.T) {
	path := harnessFixture(t, "#!/bin/sh\nexit 0\n")
	w := autopilotWorker{cfg: Config{nativeCodexPath: path}}
	cmd, err := w.interactiveCodex(t.TempDir(), "approved skill", config.LaunchProfile{Model: "model", Sandbox: "workspace-write", Approval: "on-request"}, harness.CardServer{})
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

type managedFixtureHost struct {
	sessionhost.Host
	ready error
	start func(sessionhost.Spec) (sessionhost.Session, error)
	list  func() ([]sessionhost.Session, error)
}

func (h managedFixtureHost) Available() error { return h.ready }
func (h managedFixtureHost) Start(_ context.Context, spec sessionhost.Spec) (sessionhost.Session, error) {
	return h.start(spec)
}
func (h managedFixtureHost) List(context.Context) ([]sessionhost.Session, error) { return h.list() }

func preparedInteractiveFixture(t *testing.T, main bool) (*resourceFixture, autopilotWorker, tracking.FlowView, tracking.Task, tracking.Run, OwnedResources) {
	t.Helper()
	f, w, _, _ := autopilotRetentionFixture(t, time.Second)
	view, err := resolveFlow(t.Context(), f.local, f.resources.configFile, f.owner, "")
	resourceOK(t, err)
	task, err := f.local.CreateFlowTask(view, tracking.NewTask{Title: "Managed interactive fixture"})
	resourceOK(t, err)
	claim, _, err := f.local.TriggerAutopilot(view, "intake", task.ID, task.Revision, "fixture")
	resourceOK(t, err)
	run, err := f.local.BindRun(f.owner, claim.ID, claim.Revision)
	resourceOK(t, err)
	tree, err := project.DiscoverWorktree(t.Context(), f.repo)
	resourceOK(t, err)
	var owned OwnedResources
	if main {
		owned, err = f.resources.acquireMain(t.Context(), tree, run, f.commit)
	} else {
		owned, err = f.resources.acquireSource(t.Context(), tree.Identity, run.ID, f.commit, nil)
	}
	resourceOK(t, err)
	w.cfg = Config{RuntimeDir: t.TempDir(), ConfigFile: f.resources.configFile, nativeCodexPath: "/bin/true"}
	t.Setenv("SHIPIT_CODEX_HOME", t.TempDir())
	return f, w, view, task, run, owned
}

func TestManagedLaunchRejectsFailuresBeforeStarting(t *testing.T) {
	for _, name := range []string{"profile", "unavailable host", "missing runtime", "receipt base", "receipt replay", "workspace bundle", "before hook", "run revision", "main ref drift", "workspace ownership", "workspace pin"} {
		t.Run(name, func(t *testing.T) {
			f, w, _, _, run, owned := preparedInteractiveFixture(t, name == "main ref drift")
			profile := config.LaunchProfile{}
			host := managedFixtureHost{}
			before := func(context.Context) error { return nil }
			base := filepath.Join(w.cfg.RuntimeDir, managedSessionDirectory)
			expected := error(tracking.ErrConflict)
			switch name {
			case "profile":
				profile.AddDirs = []string{filepath.Join(w.cfg.RuntimeDir, "absent")}
				expected = tracking.ErrInvalid
			case "unavailable host":
				host.ready = sessionhost.ErrUnavailable
				expected = sessionhost.ErrUnavailable
			case "missing runtime":
				w.cfg.RuntimeDir = filepath.Join(w.cfg.RuntimeDir, "missing")
				expected = os.ErrNotExist
			case "receipt base":
				resourceOK(t, os.WriteFile(base, nil, 0600))
				expected = os.ErrExist
			case "receipt replay":
				resourceOK(t, os.MkdirAll(filepath.Join(base, string(run.ID)), 0700))
				expected = os.ErrExist
			case "workspace bundle":
				_, err := f.resources.Release(t.Context(), f.owner, run.ID)
				resourceOK(t, err)
			case "before hook":
				before = func(context.Context) error { return ErrWorkspaceDirty }
				expected = ErrWorkspaceDirty
			case "run revision":
				run.Revision++
			case "main ref drift":
				fixtureGit(t, f.repo, "commit", "--allow-empty", "-m", "move main")
				expected = ErrWorkspaceDirty
			case "workspace ownership":
				resourceOK(t, os.Chmod(owned.Directory, 0777))
				expected = ErrWorkspaceOwnership
			case "workspace pin":
				fixtureGit(t, owned.Worktree, "commit", "--allow-empty", "-m", "move detached HEAD")
				expected = ErrWorkspaceDirty
			}
			err := w.runInteractiveOn(t.Context(), host, time.Hour, run, owned, profile, harness.CardServer{}, "fixture prompt", "fixture", nil, before)
			resourceError(t, err, expected)
			current, err := f.local.GetRun(f.owner, run.ID)
			resourceOK(t, err)
			if current.State != tracking.RunPrepared {
				t.Fatalf("launch intent escaped a failed preflight: %+v", current)
			}
		})
	}
}

func TestManagedMainStartFailureDoesNotPublishRunning(t *testing.T) {
	f, w, _, task, run, owned := preparedInteractiveFixture(t, true)
	host := managedFixtureHost{start: func(spec sessionhost.Spec) (sessionhost.Session, error) {
		resourceOK(t, os.WriteFile(filepath.Join(spec.StatusDir, sessionhost.ManagedExit), []byte("-2"), 0600))
		return sessionhost.Session{}, nil
	}}
	resourceOK(t, w.runInteractiveOn(t.Context(), host, time.Hour, run, owned, config.LaunchProfile{}, harness.CardServer{}, "fixture prompt", "fixture", nil, func(context.Context) error { return nil }))
	execution, err := f.local.GetHarnessExecution(f.owner, run.ID)
	resourceOK(t, err)
	if execution.InteractiveStarted || execution.Completion.Outcome != tracking.HarnessStartFailed || !execution.CapacityReleased {
		t.Fatalf("unexpected failed launch: %+v", execution)
	}
	card, err := f.local.GetTask(f.owner, task.ID)
	resourceOK(t, err)
	if card.Status != tracking.StatusFailed {
		t.Fatalf("failed launch card status: %s", card.Status)
	}
}

func TestManagedWaitRequiresConfirmedStop(t *testing.T) {
	for _, tc := range []struct {
		name      string
		outcome   tracking.HarnessOutcome
		confirmed bool
		started   bool
	}{
		{"canceled", tracking.HarnessCanceled, true, false},
		{"deadline", tracking.HarnessTimedOut, true, false},
		{"deadline between checks", tracking.HarnessTimedOut, true, false},
		{"start timeout", tracking.HarnessUncertain, false, false},
		{"ambiguous start", tracking.HarnessUncertain, false, false},
		{"labels drift", tracking.HarnessUncertain, false, false},
		{"confirmation conflict", tracking.HarnessCanceled, true, false},
		{"pane disappeared", tracking.HarnessExitFailed, true, true},
		{"card reported", tracking.HarnessExitFailed, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _, view, task, run, _ := preparedInteractiveFixture(t, false)
			bundle, err := f.local.GetRunResources(f.owner, run.ID)
			resourceOK(t, err)
			grant, err := f.local.RecordInteractiveLaunch(f.owner, run.ID, run.Revision, bundle.Revision)
			resourceOK(t, err)
			dir, err := os.OpenRoot(t.TempDir())
			resourceOK(t, err)
			defer dir.Close()
			resourceOK(t, dir.WriteFile(sessionhost.ManagedExit, []byte("torn file"), 0600))
			pane := sessionhost.Session{ID: "managed", Labels: sessionhost.Labels{Run: string(run.ID)}}
			ctx := t.Context()
			live := ctx
			calls := 0
			host := managedFixtureHost{list: func() ([]sessionhost.Session, error) {
				calls++
				if tc.name == "labels drift" {
					return []sessionhost.Session{{ID: pane.ID}}, nil
				}
				if calls == 1 {
					return []sessionhost.Session{pane}, nil
				}
				if tc.name == "card reported" {
					card, err := f.local.GetTask(f.owner, task.ID)
					resourceOK(t, err)
					_, err = f.local.UpdateCard(view, task.ID, card.Revision, tracking.CardUpdate{RunID: run.ID, Status: tracking.StatusComplete, Actor: "fixture", Summary: "complete"}, true)
					resourceOK(t, err)
					return []sessionhost.Session{pane}, nil
				}
				return nil, nil
			}}
			var startErr error
			switch tc.name {
			case "canceled":
				canceled, cancel := context.WithCancel(ctx)
				cancel()
				ctx, live = canceled, canceled
			case "deadline":
				expired, cancel := context.WithDeadline(ctx, time.Unix(1, 0))
				defer cancel()
				live = expired
			case "deadline between checks":
				live = &expiresAfterCheck{Context: ctx}
			case "ambiguous start":
				startErr = errors.New("tmux transport interrupted")
			case "confirmation conflict":
				_, err = f.local.UpdateCard(view, task.ID, task.Revision, tracking.CardUpdate{Phase: task.Phase, Status: tracking.StatusComplete, Actor: "operator", Summary: "operator took over"}, false)
				resourceOK(t, err)
				resourceOK(t, dir.WriteFile(sessionhost.ManagedStarted, nil, 0600))
			case "pane disappeared", "card reported", "labels drift":
				resourceOK(t, dir.WriteFile(sessionhost.ManagedStarted, nil, 0600))
			}
			at := time.Unix(100, 0)
			now := func() time.Time {
				at = at.Add(2 * time.Second)
				if _, err := dir.Stat(sessionhost.ManagedStop); err == nil && tc.confirmed {
					resourceOK(t, dir.WriteFile(sessionhost.ManagedExit, []byte("-1"), 0600))
				}
				return at
			}
			ticks := make(chan time.Time, 20)
			for range cap(ticks) {
				ticks <- at
			}
			got := waitInteractive(ctx, live, host, f.local, grant, pane, managedSessionFiles{root: dir}, startErr, ticks, now)
			if got.Outcome != tc.outcome || (got.ExitCode != nil) != tc.confirmed {
				t.Fatalf("unexpected completion for %s: %+v", tc.name, got)
			}
			_, err = dir.Stat(sessionhost.ManagedStop)
			resourceOK(t, err)
			execution, err := f.local.GetHarnessExecution(f.owner, run.ID)
			resourceOK(t, err)
			if execution.InteractiveStarted != tc.started || execution.CapacityReleased {
				t.Fatalf("wait published the wrong ownership evidence: %+v", execution)
			}
		})
	}
}

// expiresAfterCheck is a context whose deadline passes right after its first
// Err.
type expiresAfterCheck struct {
	context.Context
	checked bool
}

func (c *expiresAfterCheck) Err() error {
	if c.checked {
		return context.DeadlineExceeded
	}
	c.checked = true
	return nil
}

func TestManagedStartupRejectsUnwritableStopRequest(t *testing.T) {
	const run = "run_0123456789abcdef0123456789abcdef"
	runtime := t.TempDir()
	base := filepath.Join(runtime, managedSessionDirectory)
	if err := stopOrphanedInteractiveSessions(filepath.Join(runtime, "missing")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected missing runtime error: %v", err)
	}
	resourceOK(t, os.WriteFile(base, nil, 0600))
	if err := stopOrphanedInteractiveSessions(runtime); err == nil {
		t.Fatal("non-directory managed root was accepted")
	}
	resourceOK(t, os.Remove(base))
	resourceOK(t, os.Mkdir(base, 0100))
	resourceError(t, stopOrphanedInteractiveSessions(runtime), os.ErrPermission)
	resourceOK(t, os.Chmod(base, 0700))
	resourceOK(t, os.MkdirAll(filepath.Join(base, run, sessionhost.ManagedStop), 0700))
	resourceError(t, stopOrphanedInteractiveSessions(runtime), syscall.EISDIR)
}

func TestManagedLauncherSettlesReportedCardAndVerifiesTranscript(t *testing.T) {
	for _, main := range []bool{false, true} {
		t.Run(fmt.Sprint("main=", main), func(t *testing.T) {
			f, w, view, task, run, owned := preparedInteractiveFixture(t, main)
			runtime := layout(t).RuntimeDir
			resourceOK(t, os.Mkdir(runtime, 0700))
			w.cfg.RuntimeDir = runtime
			const prompt = "Exact managed prompt"
			const id = "00000000-0000-0000-0000-000000000001"
			files := filepath.Join(os.Getenv("SHIPIT_CODEX_HOME"), "sessions", run.CreatedAt.UTC().Format("2006/01/02"))
			resourceOK(t, os.MkdirAll(files, 0700))
			data := fmt.Sprintf("{\"type\":\"session_meta\",\"timestamp\":%q,\"payload\":{\"id\":%q,\"cwd\":%q}}\n{\"type\":\"event_msg\",\"payload\":{\"type\":\"user_message\",\"message\":%q}}\n", run.CreatedAt.UTC().Format(time.RFC3339Nano), id, owned.Worktree, prompt)
			resourceOK(t, os.WriteFile(filepath.Join(files, "rollout-"+id+".jsonl"), []byte(data), 0600))
			var dir string
			var pane sessionhost.Session
			calls := 0
			host := managedFixtureHost{
				start: func(spec sessionhost.Spec) (sessionhost.Session, error) {
					dir = spec.StatusDir
					pane = sessionhost.Session{ID: "managed", Labels: spec.Labels}
					resourceOK(t, os.WriteFile(filepath.Join(dir, sessionhost.ManagedStarted), nil, 0600))
					return pane, nil
				},
				list: func() ([]sessionhost.Session, error) {
					calls++
					if calls == 2 {
						actual, err := f.local.GetTask(f.owner, task.ID)
						resourceOK(t, err)
						if actual.Status != tracking.StatusRunning {
							t.Fatalf("running never confirmed: %s", actual.Status)
						}
						_, err = f.local.UpdateCard(view, task.ID, actual.Revision, tracking.CardUpdate{RunID: run.ID, Status: tracking.StatusComplete, Actor: "fixture", Summary: "complete"}, true)
						resourceOK(t, err)
						resourceOK(t, os.WriteFile(filepath.Join(dir, sessionhost.ManagedExit), []byte("0"), 0600))
					}
					return []sessionhost.Session{pane}, nil
				},
			}
			resourceOK(t, w.runInteractiveOn(t.Context(), host, time.Hour, run, owned, config.LaunchProfile{}, harness.CardServer{}, prompt, "fixture", nil, func(context.Context) error { return nil }))
			execution, err := f.local.GetHarnessExecution(f.owner, run.ID)
			resourceOK(t, err)
			if !execution.CapacityReleased || execution.Completion.Outcome != tracking.HarnessInteractiveReported ||
				execution.Completion.Result == nil || execution.Completion.Result.Continuation.SessionID != id ||
				execution.Completion.NativeWorkspaceUnavailable != main {
				t.Fatalf("incorrect terminal evidence: %+v", execution.Completion)
			}
			_, err = os.Stat(dir)
			resourceError(t, err, os.ErrNotExist)
		})
	}
}

func TestManagedDaemonCannotStartWithUnsettleableOrphan(t *testing.T) {
	cfg := layout(t)
	file := filepath.Join(cfg.RuntimeDir, managedSessionDirectory)
	resourceOK(t, os.Mkdir(cfg.RuntimeDir, 0700))
	resourceOK(t, os.WriteFile(file, nil, 0600))
	if err := Run(t.Context(), cfg); err == nil || !strings.Contains(err.Error(), "stop interrupted interactive sessions") {
		t.Fatalf("unexpected startup failure: %v", err)
	}
}

func TestCodexCardLaunchDoesNotFallBackWhenTmuxIsUnavailable(t *testing.T) {
	f, w, view, task, run, _ := preparedInteractiveFixture(t, false)
	settings, err := config.Load(w.cfg.ConfigFile)
	resourceOK(t, err)
	w.cfg.RuntimeDir = filepath.Join(w.cfg.RuntimeDir, strings.Repeat("r", 120))
	err = w.launch(t.Context(), settings, view, view.Definition.Phases[0], run, task, "", true)
	resourceError(t, err, sessionhost.ErrUnavailable)
	_, err = f.local.GetHarnessExecution(f.owner, run.ID)
	resourceError(t, err, tracking.ErrNotFound)
}

func TestMissingTmuxReleasesPreparedClaimDuringIndependentRelease(t *testing.T) {
	f, w, view, task, run, _ := preparedInteractiveFixture(t, false)
	settings, err := config.Load(w.cfg.ConfigFile)
	resourceOK(t, err)
	w.cfg.RuntimeDir = filepath.Join(w.cfg.RuntimeDir, strings.Repeat("r", 120))
	other := project.ID(strings.Repeat("a", 64))
	_, err = f.local.CreateProject(other, tracking.ProjectDraft{Name: "Independent project"})
	resourceOK(t, err)
	_, err = f.local.EnableProjectExecution(other, 0, "operator")
	resourceOK(t, err)
	independent, err := f.local.CreateTask(other, tracking.NewTask{Title: "Independent job"})
	resourceOK(t, err)
	ledger := f.local.Reservations(settings)
	competing, err := ledger.Reserve(other, independent.ID, independent.Revision)
	resourceOK(t, err)
	var released tracking.Reservation
	f.resources.local = tracking.NewLocal(f.db, func() time.Time {
		var stack [4096]byte
		n := runtime.Stack(stack[:], false)
		if released.ID == "" && strings.Contains(string(stack[:n]), "(*Reservations).Release(") {
			var err error
			released, err = ledger.Release(other, competing.ID, competing.Revision, "operator")
			resourceOK(t, err)
		}
		return run.CreatedAt.Add(time.Hour)
	})
	resourceOK(t, w.executeRun(t.Context(), settings, view, view.Definition.Phases[0], run, task, "", true))
	if released.Revision != 2 {
		t.Fatal("independent release did not commit during failed-run release")
	}
	_, err = f.local.Reservations(settings).ActiveForTask(f.owner, task.ID)
	resourceError(t, err, tracking.ErrNotFound)
	failed, err := f.local.GetTask(f.owner, task.ID)
	resourceOK(t, err)
	if failed.Status != tracking.StatusFailed {
		t.Fatalf("card status is %s", failed.Status)
	}
	workspace, err := f.resources.Get(f.owner, run.ID)
	resourceOK(t, err)
	if workspace.State != tracking.ResourcesReleased {
		t.Fatalf("workspace held: %+v", workspace)
	}
	moved, err := f.local.UpdateCard(view, task.ID, failed.Revision, tracking.CardUpdate{Phase: failed.Phase, Status: tracking.StatusQueued, Actor: "operator", Summary: "retry with tmux available"}, false)
	resourceOK(t, err)
	fresh, picked, err := f.local.TriggerAutopilot(view, "intake", moved.Task.ID, moved.Task.Revision, "operator")
	resourceOK(t, err)
	if fresh.ID == "" || fresh.ID == run.ClaimID || picked.ID != task.ID {
		t.Fatalf("fresh claim incorrect: %+v, %s", fresh, picked.ID)
	}
}
