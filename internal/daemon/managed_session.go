package daemon

import (
	"context"
	"errors"
	"io/fs"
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

func (w autopilotWorker) interactiveCodex(dir, prompt string, profile config.LaunchProfile, server harness.CardServer) (*exec.Cmd, error) {
	if profile.MissingDir() != "" {
		return nil, tracking.ErrInvalid
	}
	return harness.ManagedCodexCommand(w.cfg.nativeCodexPath, dir, prompt, harness.LaunchOptions{
		Model: profile.Model, Effort: profile.Effort, Sandbox: profile.Sandbox, Approval: profile.Approval, AddDirs: profile.AddDirs, MCP: server,
	})
}

func (w autopilotWorker) runInteractive(ctx context.Context, limit time.Duration, run tracking.Run, owned OwnedResources, profile config.LaunchProfile,
	server harness.CardServer, binary, prompt, title string, env []string, before func(context.Context) error) error {
	host := sessionhost.NewTmux(w.cfg.RuntimeDir, []string{binary, "session-exec"})
	return w.runInteractiveOn(ctx, host, limit, run, owned, profile, server, prompt, title, env, before)
}

func (w autopilotWorker) runInteractiveOn(ctx context.Context, host sessionhost.Host, limit time.Duration, run tracking.Run, owned OwnedResources, profile config.LaunchProfile,
	server harness.CardServer, prompt, title string, env []string, before func(context.Context) error) error {
	cmd, err := w.interactiveCodex(owned.Worktree, prompt, profile, server)
	if err != nil {
		return err
	}
	if err := host.Available(); err != nil {
		return err
	}
	root, err := os.OpenRoot(w.cfg.RuntimeDir)
	if err != nil {
		return err
	}
	defer root.Close()
	if err := root.MkdirAll(managedSessionDirectory, 0700); err != nil {
		return err
	}
	dir := filepath.Join(managedSessionDirectory, string(run.ID))
	if err := root.Mkdir(dir, 0700); err != nil {
		return err
	}
	files := managedSessionFiles{root, dir}
	settled := false
	defer func() {
		if settled {
			_ = root.RemoveAll(dir)
		}
	}()
	labels := sessionhost.Labels{Project: string(run.ProjectID), Task: string(run.TaskID), Phase: string(run.Phase),
		Harness: "codex", Kind: run.Skill, Run: string(run.ID)}
	spec := sessionhost.Spec{Dir: owned.Worktree, Argv: cmd.Args, Env: append(cmd.Env, env...), Labels: labels, Title: title, StatusDir: filepath.Join(root.Name(), dir)}
	m := w.runner.resources
	var grant tracking.HarnessLaunch
	var pane sessionhost.Session
	var startErr error
	var bundle tracking.RunResources
	_, err = m.operate(ctx, func() (OwnedResources, error) {
		var err error
		bundle, err = m.local.GetRunResources(run.ProjectID, run.ID)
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
	live, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	completion := waitInteractive(ctx, live, host, m.local, grant, pane, files, startErr, tick.C, time.Now)
	if completion.Outcome != tracking.HarnessUncertain {
		if reported, _ := m.local.InteractiveRunReported(grant); reported {
			completion.Outcome = tracking.HarnessInteractiveReported
			verify, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer cancel()
			if continuation := interactiveContinuation(verify, grant.Run(), owned.Worktree, prompt); continuation.SessionID != "" {
				completion.Result = &harness.Result{Status: harness.ResultSuccess, Continuation: continuation}
				completion.Observations = []harness.EventKind{harness.EventResult}
				completion.NativeWorkspaceUnavailable = m.verifyContinuationWorkspace(verify, bundle) != nil
			}
		}
	}
	_, err = m.local.FinishHarnessExecution(grant, completion)
	settled = err == nil && completion.Outcome != tracking.HarnessUncertain
	return err
}

func waitInteractive(ctx, live context.Context, host sessionhost.Host, local *tracking.Local, grant tracking.HarnessLaunch,
	pane sessionhost.Session, files managedSessionFiles, startErr error, ticks <-chan time.Time, now func() time.Time) tracking.HarnessCompletion {
	startDeadline := now().Add(10 * time.Second)
	nextPresenceCheck := now()
	var stopDeadline time.Time
	var stop tracking.HarnessOutcome
	started := false
	for {
		if raw, err := files.root.ReadFile(files.path(sessionhost.ManagedExit)); err == nil {
			code, err := strconv.Atoi(string(raw))
			if err == nil {
				return interactiveCompletion(code, stop)
			}
		}
		if stop == "" {
			// Read once: the limit can pass between two reads.
			ended := live.Err()
			switch {
			case errors.Is(ended, context.DeadlineExceeded) && ctx.Err() == nil:
				stop = tracking.HarnessTimedOut
			case ended != nil:
				stop = tracking.HarnessCanceled
			case startErr != nil || !started && now().After(startDeadline):
				stop = tracking.HarnessStartFailed
			case !started:
				if _, err := files.root.Stat(files.path(sessionhost.ManagedStarted)); err == nil {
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
				} else if now().After(nextPresenceCheck) {
					nextPresenceCheck = now().Add(time.Second)
					sessions, err := host.List(live)
					if err == nil && !slices.ContainsFunc(sessions, func(candidate sessionhost.Session) bool {
						return candidate.ID == pane.ID && candidate.Labels == pane.Labels
					}) {
						stop = tracking.HarnessExitFailed
					}
				}
			}
			if stop != "" {
				_ = files.requestStop()
				stopDeadline = now().Add(4 * time.Second)
			}
		} else if now().After(stopDeadline) {
			return interactiveCompletion(-3, "")
		}
		<-ticks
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

type managedSessionFiles struct {
	root *os.Root
	dir  string
}

func (f managedSessionFiles) path(name string) string {
	return filepath.Join(f.dir, name)
}

func (f managedSessionFiles) requestStop() error {
	return f.root.WriteFile(f.path(sessionhost.ManagedStop), nil, 0600)
}

func stopOrphanedInteractiveSessions(runtime string) error {
	root, err := os.OpenRoot(runtime)
	if err != nil {
		return err
	}
	defer root.Close()
	entries, err := fs.ReadDir(root.FS(), managedSessionDirectory)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.IsDir() && tracking.RunID(entry.Name()).Valid() {
			if err := (managedSessionFiles{root, filepath.Join(managedSessionDirectory, entry.Name())}).requestStop(); err != nil {
				return err
			}
		}
	}
	return nil
}
