package daemon

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"time"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/harness"
	"github.com/contribyard/shipit/internal/sessionhost"
	"github.com/contribyard/shipit/internal/tracking"
)

const managedSessionDirectory = "managed-sessions"

func (w autopilotWorker) interactiveCodex(dir, prompt string, profile config.LaunchProfile) (*exec.Cmd, error) {
	if profile.MissingDir() != "" {
		return nil, tracking.ErrInvalid
	}
	return harness.ManagedCodexCommand(w.cfg.nativeCodexPath, dir, prompt, harness.LaunchOptions{
		Model: profile.Model, Effort: profile.Effort, Sandbox: profile.Sandbox, Approval: profile.Approval, AddDirs: profile.AddDirs,
	})
}

func (w autopilotWorker) runInteractive(ctx context.Context, run tracking.Run, owned OwnedResources, profile config.LaunchProfile,
	binary, prompt, title string, env []string, before func(context.Context) error) error {
	cmd, err := w.interactiveCodex(owned.Worktree, prompt, profile)
	if err != nil {
		return err
	}
	host := sessionhost.NewTmux(w.cfg.RuntimeDir, []string{binary, "session-exec"})
	if err := host.Available(); err != nil {
		return err
	}
	base := filepath.Join(w.cfg.RuntimeDir, managedSessionDirectory)
	if err := os.MkdirAll(base, 0700); err != nil {
		return err
	}
	dir := filepath.Join(base, string(run.ID))
	if err := os.Mkdir(dir, 0700); err != nil {
		return err
	}
	settled := false
	defer func() {
		if settled {
			_ = os.RemoveAll(dir)
		}
	}()
	writes, err := os.OpenRoot(dir)
	if err != nil {
		settled = true
		return err
	}
	defer writes.Close()
	labels := sessionhost.Labels{Project: string(run.ProjectID), Task: string(run.TaskID), Phase: string(run.Phase),
		Harness: "codex", Kind: run.Skill, Run: string(run.ID)}
	spec := sessionhost.Spec{Dir: owned.Worktree, Argv: cmd.Args, Env: append(cmd.Env, env...), Labels: labels, Title: title, StatusDir: dir}
	m := w.runner.resources
	var grant tracking.HarnessLaunch
	var pane sessionhost.Session
	var startErr error
	_, err = m.operate(ctx, func() (OwnedResources, error) {
		bundle, err := m.local.GetRunResources(run.ProjectID, run.ID)
		if err != nil || bundle.State != tracking.ResourcesReady {
			return owned, errors.Join(tracking.ErrConflict, err)
		}
		start := func(ctx context.Context) (OwnedResources, error) {
			if err := before(ctx); err != nil {
				return owned, err
			}
			var err error
			grant, err = m.local.RecordInteractiveLaunch(run.ProjectID, run.ID, run.Revision, bundle.Revision)
			if err != nil {
				return owned, err
			}
			pane, startErr = host.Start(ctx, spec)
			return owned, nil
		}
		if bundle.Main != "" {
			if _, err := verifyAutopilotMain(ctx, bundle); err != nil {
				return owned, err
			}
			return start(ctx)
		}
		return m.withWorkspace(ctx, bundle, func(ctx context.Context, work workspace) (OwnedResources, error) {
			if _, err := m.prepareWorkspace(ctx, work); err != nil {
				return owned, err
			}
			if err := work.pinned(bundle.Worktree); err != nil {
				return owned, err
			}
			return start(ctx)
		})
	})
	if err != nil {
		settled = true
		return err
	}
	completion := waitInteractive(ctx, host, m.local, grant, pane, writes, startErr)
	if completion.Outcome != tracking.HarnessUncertain {
		if reported, _ := m.local.InteractiveRunReported(grant); reported {
			completion.Outcome = tracking.HarnessInteractiveReported
			verify, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer cancel()
			current, readErr := m.local.GetRun(run.ProjectID, run.ID)
			if readErr != nil {
				return readErr
			}
			if continuation := interactiveContinuation(verify, current, owned.Worktree, prompt); continuation.SessionID != "" {
				completion.Result = &harness.Result{Status: harness.ResultSuccess, Continuation: continuation}
				completion.Observations = []harness.EventKind{harness.EventResult}
				bundle, err := m.local.GetRunResources(run.ProjectID, run.ID)
				completion.NativeWorkspaceUnavailable = err != nil || m.verifyContinuationWorkspace(verify, bundle) != nil
			}
		}
	}
	_, err = m.local.FinishHarnessExecution(grant, completion)
	settled = err == nil && completion.Outcome != tracking.HarnessUncertain
	return err
}

func waitInteractive(ctx context.Context, host sessionhost.Host, local *tracking.Local, grant tracking.HarnessLaunch,
	pane sessionhost.Session, dir *os.Root, startErr error) tracking.HarnessCompletion {
	live, cancel := context.WithTimeout(ctx, autopilotTimeout)
	defer cancel()
	startDeadline := time.Now().Add(10 * time.Second)
	nextPresenceCheck := time.Now()
	var stopDeadline time.Time
	var stop tracking.HarnessOutcome
	started := false
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		if raw, err := dir.ReadFile(sessionhost.ManagedExit); err == nil {
			code, err := strconv.Atoi(string(raw))
			if err == nil {
				return interactiveCompletion(code, stop)
			}
		}
		if stop == "" {
			switch {
			case errors.Is(live.Err(), context.DeadlineExceeded) && ctx.Err() == nil:
				stop = tracking.HarnessTimedOut
			case live.Err() != nil:
				stop = tracking.HarnessCanceled
			case startErr != nil || !started && time.Now().After(startDeadline):
				stop = tracking.HarnessStartFailed
			case !started:
				if _, err := dir.Stat(sessionhost.ManagedStarted); err == nil {
					sessions, err := host.List(live)
					if err == nil && slices.ContainsFunc(sessions, func(candidate sessionhost.Session) bool {
						return candidate.ID == pane.ID && candidate.Labels == pane.Labels
					}) {
						if local.ConfirmInteractiveLaunch(grant) == nil {
							started = true
						} else {
							stop = tracking.HarnessCanceled
						}
					}
				}
			default:
				reported, err := local.InteractiveRunReported(grant)
				if reported || err != nil {
					stop = tracking.HarnessExitFailed
				} else if time.Now().After(nextPresenceCheck) {
					nextPresenceCheck = time.Now().Add(time.Second)
					sessions, err := host.List(live)
					if err == nil && !slices.ContainsFunc(sessions, func(candidate sessionhost.Session) bool {
						return candidate.ID == pane.ID && candidate.Labels == pane.Labels
					}) {
						stop = tracking.HarnessExitFailed
					}
				}
			}
			if stop != "" {
				_ = dir.WriteFile(sessionhost.ManagedStop, nil, 0600)
				stopDeadline = time.Now().Add(4 * time.Second)
			}
		} else if time.Now().After(stopDeadline) {
			return interactiveCompletion(-3, "")
		}
		<-tick.C
	}
}

func interactiveCompletion(code int, stop tracking.HarnessOutcome) tracking.HarnessCompletion {
	if code == -2 {
		return tracking.HarnessCompletion{Outcome: tracking.HarnessStartFailed}
	}
	completion := tracking.HarnessCompletion{Stdout: tracking.HarnessOutput{Unavailable: true}, Stderr: tracking.HarnessOutput{Unavailable: true}}
	if code < -1 || code > 255 {
		completion.Outcome = tracking.HarnessUncertain
		return completion
	}
	completion.ExitCode = &code
	switch {
	case stop == tracking.HarnessCanceled || stop == tracking.HarnessTimedOut:
		completion.Outcome = stop
	case code == 0:
		completion.Outcome = tracking.HarnessMissingResult
	default:
		completion.Outcome = tracking.HarnessExitFailed
	}
	return completion
}

func stopOrphanedInteractiveSessions(runtime string) error {
	base := filepath.Join(runtime, managedSessionDirectory)
	entries, err := os.ReadDir(base)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(base)
	if err != nil {
		return err
	}
	defer root.Close()
	for _, entry := range entries {
		if entry.IsDir() && tracking.RunID(entry.Name()).Valid() {
			if err := root.WriteFile(filepath.Join(entry.Name(), sessionhost.ManagedStop), nil, 0600); err != nil {
				return err
			}
		}
	}
	return nil
}
