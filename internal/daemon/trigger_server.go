package daemon

import (
	"context"
	"log"
	"time"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/flow"
	"github.com/contribyard/shipit/internal/tracking"
)

// triggerTimeout bounds how long a manual trigger waits for its supervisor
// loop, including stopping a running script before it starts again.
const triggerTimeout = 30 * time.Second

type scriptRestartRequest struct {
	key   phaseScriptKey
	reply chan scriptRestartResult
}

type scriptRestartResult struct {
	stopped bool
	err     error
}

type watcherRunRequest struct {
	key   phaseScriptKey
	task  tracking.TaskID
	reply chan WatcherRunReceipt
}

// trigger admits a manual run of the phase's autopilot skill on one card and
// starts it through the same bind and launch path as an automatic claim.
func (s phaseRuns) trigger(p phaseTriggerRequest) (PhaseRunReceipt, error) {
	if !p.ProjectID.Valid() || !flow.ValidName(p.Phase) || !p.TaskID.Valid() || p.Revision == 0 || !tracking.ValidInboxActor(p.Actor) {
		return PhaseRunReceipt{}, tracking.ErrInvalid
	}
	local := s.worker.runner.resources.local
	settings, err := config.Load(s.worker.cfg.ConfigFile)
	if err != nil {
		return PhaseRunReceipt{}, err
	}
	view, err := resolveFlow(s.ctx, local, s.worker.cfg.ConfigFile, p.ProjectID, "")
	if err != nil {
		return PhaseRunReceipt{}, err
	}
	claim, task, err := local.TriggerAutopilot(view, p.Phase, p.TaskID, p.Revision, p.Actor)
	if err != nil {
		return PhaseRunReceipt{}, err
	}
	log.Printf("shipit: %q triggered a manual %s run on task %s in project %s", p.Actor, p.Phase, p.TaskID, p.ProjectID)
	return s.start(settings, view, p.Phase, claim, task, "", true)
}

// start binds an admitted claim and launches its run in the background.
func (s phaseRuns) start(settings config.Config, view tracking.FlowView, name string, claim tracking.Reservation, task tracking.Task, input string, interactive ...bool) (PhaseRunReceipt, error) {
	w := s.worker
	run, err := w.bind(settings, claim)
	if err == nil {
		for _, phase := range view.Definition.Phases {
			if phase.Name == name {
				s.active.Go(func() {
					logAutopilotFailure(claim.ID, w.executeRun(s.ctx, settings, view, phase, run, task, input, interactive...))
				})
				break
			}
		}
	}
	return PhaseRunReceipt{RunID: run.ID}, err
}

func validPhaseScope(p phaseScopeRequest) bool {
	return p.ProjectID.Valid() && flow.ValidName(p.Phase) && (p.TaskID == "" || p.TaskID.Valid()) && tracking.ValidInboxActor(p.Actor)
}

func (s phaseRuns) declaredPhase(ctx context.Context, p phaseScopeRequest, declares func(flow.Phase) bool) (tracking.FlowView, error) {
	view, err := resolveFlow(ctx, s.worker.runner.resources.local, s.worker.cfg.ConfigFile, p.ProjectID, "")
	if err != nil {
		return tracking.FlowView{}, err
	}
	for _, phase := range view.Definition.Phases {
		if phase.Name == p.Phase && declares(phase) {
			return view, nil
		}
	}
	return tracking.FlowView{}, tracking.ErrInvalid
}

// restartScript asks the script supervisor to stop the phase's running
// process, if any, and start it again at once with its backoff reset.
func (s phaseRuns) restartScript(ctx context.Context, p phaseScopeRequest) (ScriptRestartReceipt, error) {
	if !validPhaseScope(p) || p.TaskID != "" {
		return ScriptRestartReceipt{}, tracking.ErrInvalid
	}
	view, err := s.declaredPhase(ctx, p, func(phase flow.Phase) bool { return phase.Autopilot != nil && phase.Autopilot.Script != "" })
	if err != nil {
		return ScriptRestartReceipt{}, err
	}
	// Only a script the daemon wants running can restart: autopilot on,
	// execution enabled and the phase trusted.
	if view.AutopilotLabel(tracking.Phase(p.Phase)) != "on" {
		return ScriptRestartReceipt{}, tracking.ErrConflict
	}
	reply := make(chan scriptRestartResult, 1)
	result, err := exchange(ctx, s.restarts, scriptRestartRequest{phaseScriptKey{p.ProjectID, p.Phase}, reply}, reply)
	if err == nil {
		err = result.err
	}
	if err != nil {
		return ScriptRestartReceipt{}, err
	}
	log.Printf("shipit: %q restarted the %s script in project %s", p.Actor, p.Phase, p.ProjectID)
	return ScriptRestartReceipt{Phase: tracking.Phase(p.Phase), Stopped: result.stopped}, nil
}

// runWatchers asks the watcher supervisor to run the phase's watchers now.
func (s phaseRuns) runWatchers(ctx context.Context, p phaseScopeRequest) (WatcherRunReceipt, error) {
	if !validPhaseScope(p) {
		return WatcherRunReceipt{}, tracking.ErrInvalid
	}
	view, err := s.declaredPhase(ctx, p, func(phase flow.Phase) bool { return len(phase.Watchers) != 0 })
	if err != nil {
		return WatcherRunReceipt{}, err
	}
	local := s.worker.runner.resources.local
	control, err := local.GetProjectExecution(p.ProjectID)
	if err != nil {
		return WatcherRunReceipt{}, err
	}
	if control.State != tracking.ExecutionEnabled || !view.PhaseTrusted(p.Phase) || view.ObservationUnavailable {
		return WatcherRunReceipt{}, tracking.ErrConflict
	}
	if p.TaskID != "" {
		task, err := local.GetTask(p.ProjectID, p.TaskID)
		if err != nil {
			return WatcherRunReceipt{}, err
		}
		if task.Phase != tracking.Phase(p.Phase) {
			return WatcherRunReceipt{}, tracking.ErrConflict
		}
	}
	reply := make(chan WatcherRunReceipt, 1)
	receipt, err := exchange(ctx, s.watcherRuns, watcherRunRequest{phaseScriptKey{p.ProjectID, p.Phase}, p.TaskID, reply}, reply)
	if err != nil {
		return WatcherRunReceipt{}, err
	}
	log.Printf("shipit: %q ran %s watchers in project %s now: %d started, %d already running", p.Actor, p.Phase, p.ProjectID, receipt.Started, receipt.Running)
	return receipt, nil
}

// exchange hands one request to a supervisor loop and waits for its reply.
func exchange[Q, R any](ctx context.Context, requests chan<- Q, request Q, reply <-chan R) (R, error) {
	ctx, cancel := context.WithTimeout(ctx, triggerTimeout)
	defer cancel()
	var zero R
	select {
	case requests <- request:
	case <-ctx.Done():
		return zero, ctx.Err()
	}
	select {
	case result := <-reply:
		return result, nil
	case <-ctx.Done():
		return zero, ctx.Err()
	}
}

// restartScript stops a running attempt, as a changed generation does, and
// clears any crash backoff so the caller starts the script at once. The
// caller has reconciled finished attempts first.
func restartScript(ctx context.Context, key phaseScriptKey, states map[phaseScriptKey]scriptState, desired map[phaseScriptKey]desiredScript) (bool, error) {
	if _, wanted := desired[key]; !wanted {
		return false, tracking.ErrConflict
	}
	attempt := states[key].attempt
	if attempt != nil {
		attempt.cancel()
		select {
		case <-attempt.done:
		case <-ctx.Done():
			return false, ctx.Err()
		}
	}
	states[key] = scriptState{}
	return attempt != nil, nil
}

// runWatchersNow makes every desired watcher of the request due at once,
// except one still running for its card, which is counted instead.
func runWatchersNow(states map[watcherKey]watcherAttempt, desired map[watcherKey]watcherSpec, req watcherRunRequest) WatcherRunReceipt {
	var receipt WatcherRunReceipt
	for key := range desired {
		if key.phaseScriptKey != req.key || req.task != "" && key.task != req.task {
			continue
		}
		if state, found := states[key]; found {
			select {
			case <-state.done:
				state.next = time.Time{}
				states[key] = state
			default:
				receipt.Running++
				continue
			}
		}
		receipt.Started++
	}
	return receipt
}
