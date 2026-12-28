package daemon

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"

	"github.com/contribyard/shipit/internal/harness"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/sessionhost"
	"github.com/contribyard/shipit/internal/tracking"
)

// dispatchOpenRun reopens the conversation of an ended autopilot run in a
// session on Shipit's tmux server.
const dispatchOpenRun = "dispatch.open_run"

const (
	codeRunBusy      errorCode = "run_busy"
	codeRunMissing   errorCode = "run_missing"
	codeRunWorkspace errorCode = "run_workspace"
	codeRunProcess   errorCode = "run_process"
	codeRunHarness   errorCode = "run_harness"
)

var (
	// ErrRunProcess is a harness process that still runs in the checkout of
	// the run: a second one would share its conversation and its files. An
	// end of a session tmux no longer lists reports it for any process.
	ErrRunProcess = errors.New("a harness process still runs in the run's workspace")
	// ErrWorkspaceLive is a workspace that is kept because a process may
	// still work in it.
	ErrWorkspaceLive = errors.New("a process may still run in the workspace")
)

// RunSessionRequest names the ended run a person reviewed. The daemon
// resolves the conversation, the harness and the checkout from its records.
type RunSessionRequest struct {
	ProjectID project.ID      `json:"project_id"`
	TaskID    tracking.TaskID `json:"task_id"`
	RunID     tracking.RunID  `json:"run_id"`
	// Revision is the task revision the person reviewed.
	Revision uint64 `json:"revision"`
}

func (p RunSessionRequest) valid() bool {
	return (taskScope{projectScope{p.ProjectID}, p.TaskID}).valid() && p.RunID.Valid() && p.Revision != 0
}

// OpenRunSession asks the daemon to reopen the conversation of an ended
// autopilot run and returns the record of its session. Asked again while
// that session runs, it returns the same record. tracking.ErrRunBusy says
// that something else holds the card or the conversation.
func (c Client) OpenRunSession(ctx context.Context, p RunSessionRequest) (tracking.DispatchSession, error) {
	if !p.valid() {
		return tracking.DispatchSession{}, tracking.ErrInvalid
	}
	return callTracking(ctx, c, dispatchOpenRun, p, func(got tracking.DispatchSession) bool {
		return got.Valid() && got.End == "" && got.ProjectID == p.ProjectID && got.TaskID == p.TaskID && got.Run == p.RunID
	}, true)
}

// runSessionName is the one name a session of the run can have, so tmux
// itself refuses a second one.
func runSessionName(run tracking.RunID) string { return "shipit-resume-" + string(run) }

// openRun reopens the conversation of an ended run in its own checkout. The
// record that holds the card and the workspace is committed before tmux is
// asked, and only then can the session start.
func (d *dispatchSessions) openRun(ctx context.Context, p RunSessionRequest) (tracking.DispatchSession, error) {
	var none tracking.DispatchSession
	if !p.valid() {
		return none, tracking.ErrInvalid
	}
	found, err := d.local.FindRunConversation(p.ProjectID, p.TaskID, p.RunID, p.Revision)
	if err != nil {
		return none, err
	}
	launch, err := d.launchOptions(p.ProjectID, p.TaskID, found.Harness, found.Phase, found.Harness)
	if err != nil {
		return none, err
	}
	owned := describeResources(found.Workspace)
	cmd, err := harness.ResumeRunCommand(ctx, found.Harness, owned.Worktree, found.ID, launch)
	if err != nil {
		return none, err
	}
	if err := cardTools(ctx, found.Harness, launch); err != nil {
		return none, err
	}
	if d.host.Available() != nil {
		return none, ErrDispatchTmux
	}
	if err := d.verify(ctx, found.Workspace); err != nil {
		return none, errors.Join(tracking.ErrRunWorkspace, err)
	}
	name := runSessionName(p.RunID)
	spec := sessionhost.Spec{Name: name, Dir: owned.Worktree, Argv: cmd.Args, Env: d.environment(cmd.Env, owned.Worktree),
		Labels: sessionhost.Labels{Project: string(p.ProjectID), Task: string(p.TaskID), Harness: found.Harness,
			Kind: tracking.DispatchKindResume, Phase: string(found.Phase), Conversation: found.ID},
		Title: "task " + string(p.TaskID)[:8] + " · " + dispatchHarnessName(found.Harness)}
	// Used only when no session explains the process.
	_, processes, _ := listWorkspaceProcesses(found.Workspace)
	occupied := harnessRuns(found.Harness, processes)

	if err := d.acquire(ctx); err != nil {
		return none, err
	}
	defer d.release()
	open, err := d.local.OpenDispatchSessions()
	if err != nil {
		return none, err
	}
	live, listed := d.look(ctx)
	if listed != nil && !errors.Is(listed, sessionhost.ErrNoServer) {
		return none, errors.Join(ErrDispatchHost, listed)
	}
	open = d.conclude(ctx, open, live, listed)
	for _, record := range open {
		if record.Harness != found.Harness || record.Conversation != found.ID {
			continue
		}
		if record.Run == p.RunID && slices.ContainsFunc(live, func(s sessionhost.Session) bool { return s.ID == record.Session }) {
			return record, nil
		}
		return none, tracking.ErrRunBusy
	}
	// An open whose record was closed may have left its session running.
	left := slices.IndexFunc(live, func(s sessionhost.Session) bool {
		s.Labels.Phase = spec.Labels.Phase
		return s.ID == name && s.Labels == spec.Labels && s.Dir == spec.Dir
	})
	if occupied && left < 0 {
		return none, ErrRunProcess
	}
	d.sweep(ctx, open, live, listed)
	if ctx.Err() != nil {
		return none, errors.Join(ErrDispatchHost, ctx.Err())
	}

	// From here on the open does not follow ctx, as in start.
	own := context.WithoutCancel(ctx)
	recording, cancel := context.WithTimeout(own, d.hostTimeout)
	record, err := d.local.RecordRunSession(recording, tracking.DispatchSession{Session: name, ProjectID: p.ProjectID, TaskID: p.TaskID,
		Run: p.RunID, Dir: spec.Dir}, p.Revision)
	cancel()
	if err != nil {
		return none, err
	}
	var started sessionhost.Session
	if left >= 0 {
		started = live[left]
	} else {
		starting, cancel := context.WithTimeout(own, d.startTimeout)
		started, err = d.host.Start(starting, spec)
		cancel()
	}
	if err != nil {
		if !errors.Is(err, sessionhost.ErrUncertain) {
			ending, cancel := context.WithTimeout(own, d.hostTimeout)
			defer cancel()
			_, _ = d.local.EndDispatchSession(ending, name, tracking.DispatchEndUnobserved)
		}
		// The record of a session tmux may have created stays open: the
		// watch confirms the session, or closes the record without one.
		return none, errors.Join(ErrDispatchHost, err)
	}
	d.watched[name] = true
	return d.confirm(own, record, started.Server), nil
}

// confirm records the server of the session of a run that tmux showed. A
// record that could not be written stays unconfirmed for the next look.
func (d *dispatchSessions) confirm(ctx context.Context, record tracking.DispatchSession, server int) tracking.DispatchSession {
	ctx, cancel := context.WithTimeout(ctx, d.hostTimeout)
	defer cancel()
	if confirmed, err := d.local.ConfirmRunSession(ctx, record.Session, server); err == nil {
		return confirmed
	}
	return record
}

// harnessRuns reports a process of the harness among those of a checkout.
// Other processes, such as a development server a run left, do not stop a
// person from reading the conversation.
func harnessRuns(adapter string, processes []tracking.LiveProcess) bool {
	return slices.ContainsFunc(processes, func(process tracking.LiveProcess) bool {
		return slices.ContainsFunc(strings.Fields(process.Command), func(word string) bool { return filepath.Base(word) == adapter })
	})
}

// isLost reports an open record of a reopened run whose session tmux does
// not list, or that has no server to ask, while nothing proves that the
// server it started on ended. Its hold needs a person. A record whose start
// was not confirmed is settled by the next looks instead.
func isLost(record tracking.DispatchSession, listed error) bool {
	return record.Run != "" && record.ServerPID != 0 && (listed == nil || errors.Is(listed, sessionhost.ErrNoServer))
}

// lostSession is the lost session that holds the card of a task, or nil.
func (d *dispatchSessions) lostSession(owner project.ID, task tracking.TaskID) *tracking.DispatchSession {
	var lost *tracking.DispatchSession
	d.lost.Range(func(_, value any) bool {
		if record := value.(tracking.DispatchSession); record.ProjectID == owner && record.TaskID == task {
			lost = &record
		}
		return lost == nil
	})
	return lost
}

// endLost closes the record of a lost session because a person asked for it.
// The session may still run on a server that cannot be reached, so the
// record stays while any process works in the run's checkout, or when that
// cannot be checked.
func (d *dispatchSessions) endLost(ctx context.Context, record tracking.DispatchSession) (DispatchEnded, error) {
	bundle, err := d.local.GetRunResources(record.ProjectID, record.Run)
	if err != nil {
		return DispatchEnded{}, err
	}
	if inspectWorkspace(bundle).Outcome != tracking.ProcessCheckClear {
		return DispatchEnded{}, ErrRunProcess
	}
	return d.close(ctx, record.Session)
}
