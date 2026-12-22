package daemon

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"sync"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/flow"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/tracking"
)

const phaseRunMethod = "flow.run"
const MaxPhaseInput = 16 << 10

const codePhaseCapacity errorCode = "phase_capacity"

var ErrPhaseCapacity = errors.New("phase concurrency occupied")

type phaseRunRequest struct {
	ProjectID project.ID      `json:"project_id"`
	Phase     string          `json:"phase"`
	TaskID    tracking.TaskID `json:"task_id,omitempty"`
	Input     string          `json:"input"`
}

type PhaseRunReceipt struct {
	RunID tracking.RunID `json:"run_id"`
}

func ValidPhaseInput(input string) bool {
	return len(input) <= MaxPhaseInput && len(input) > 0 && input[0] == '{' && jsontext.Value(input).IsValid()
}

func (c Client) RunPhase(ctx context.Context, owner project.ID, phase string, task tracking.TaskID, input string) (PhaseRunReceipt, error) {
	return callTracking(ctx, c, phaseRunMethod, phaseRunRequest{owner, phase, task, input}, func(receipt PhaseRunReceipt) bool {
		return receipt.RunID.Valid()
	}, true)
}

type phaseRuns struct {
	worker      autopilotWorker
	ctx         context.Context
	active      *sync.WaitGroup
	restarts    chan scriptRestartRequest
	watcherRuns chan watcherRunRequest
}

func (s phaseRuns) dispatch(ctx context.Context, req request) (any, errorCode) {
	switch req.Method {
	case phaseTriggerMethod:
		return track(ctx, req.Params, s.trigger)
	case scriptRestartMethod:
		return track(ctx, req.Params, func(p phaseScopeRequest) (ScriptRestartReceipt, error) { return s.restartScript(ctx, p) })
	case watchersRunMethod:
		return track(ctx, req.Params, func(p phaseScopeRequest) (WatcherRunReceipt, error) { return s.runWatchers(ctx, p) })
	default:
		return track(ctx, req.Params, s.admit)
	}
}

func (s phaseRuns) admit(p phaseRunRequest) (PhaseRunReceipt, error) {
	if !p.ProjectID.Valid() || !flow.ValidName(p.Phase) || p.TaskID != "" && !p.TaskID.Valid() || !ValidPhaseInput(p.Input) {
		return PhaseRunReceipt{}, tracking.ErrInvalid
	}
	w := s.worker
	local := w.runner.resources.local
	settings, err := config.Load(w.cfg.ConfigFile)
	if err != nil {
		return PhaseRunReceipt{}, err
	}
	view, err := resolveFlow(s.ctx, local, w.cfg.ConfigFile, p.ProjectID, "")
	if err != nil {
		return PhaseRunReceipt{}, err
	}
	claim, task, err := local.ReserveScriptRun(view, p.Phase, p.TaskID)
	if err != nil {
		return PhaseRunReceipt{}, err
	}
	return s.start(settings, view, p.Phase, claim, task, p.Input, false)
}
