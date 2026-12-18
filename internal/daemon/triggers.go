package daemon

import (
	"context"

	"github.com/contribyard/shipit/internal/flow"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/tracking"
)

// Manual triggers (Task 65). Each one starts an automation that the
// phase already declares, now, on the operator's request. None of them is
// available to a run-scoped flow credential.
const (
	phaseTriggerMethod  = "flow.trigger"
	scriptRestartMethod = "flow.script.restart"
	watchersRunMethod   = "flow.watchers.run"
)

type phaseTriggerRequest struct {
	ProjectID project.ID      `json:"project_id"`
	Phase     string          `json:"phase"`
	TaskID    tracking.TaskID `json:"task_id"`
	Revision  uint64          `json:"revision"`
	Actor     string          `json:"actor"`
}

// TriggerRun starts the phase's autopilot skill on one card now, through the
// same claim, launch, retry and recovery path as an automatic run. The
// card revision fences the request. The autopilot toggle may be off; project
// execution must be enabled and the phase trusted. A phase without a free
// slot refuses with ErrPhaseCapacity rather than queueing.
func (c Client) TriggerRun(ctx context.Context, owner project.ID, phase string, task tracking.TaskID, revision uint64, actor string) (PhaseRunReceipt, error) {
	return callTracking(ctx, c, phaseTriggerMethod, phaseTriggerRequest{owner, phase, task, revision, actor}, func(receipt PhaseRunReceipt) bool {
		return receipt.RunID.Valid()
	}, true)
}

type phaseScopeRequest struct {
	ProjectID project.ID      `json:"project_id"`
	Phase     string          `json:"phase"`
	TaskID    tracking.TaskID `json:"task_id,omitempty"`
	Actor     string          `json:"actor"`
}

// ScriptRestartReceipt reports a supervised script restart.
type ScriptRestartReceipt struct {
	Phase tracking.Phase `json:"phase"`
	// Stopped is true when a running process was stopped first; false when
	// the script was waiting out its crash backoff.
	Stopped bool `json:"stopped"`
}

// RestartPhaseScript stops the phase's supervised script, if it is running,
// and starts it again at once with its crash backoff reset. Only a script
// the daemon currently wants running can be restarted.
func (c Client) RestartPhaseScript(ctx context.Context, owner project.ID, phase, actor string) (ScriptRestartReceipt, error) {
	return callTracking(ctx, c, scriptRestartMethod, phaseScopeRequest{owner, phase, "", actor}, func(receipt ScriptRestartReceipt) bool {
		return string(receipt.Phase) == phase && flow.ValidName(phase)
	}, true)
}

// WatcherRunReceipt counts the watcher runs a run-now request started and
// those it left alone because they were already running.
type WatcherRunReceipt struct {
	Started int `json:"started"`
	Running int `json:"running"`
}

// RunWatchersNow runs every watcher of the phase now, for one card when task
// is set and otherwise for every card in the phase. Status filters apply. A
// watcher already running for a card is not doubled; each started watcher's
// interval restarts from this run.
func (c Client) RunWatchersNow(ctx context.Context, owner project.ID, phase string, task tracking.TaskID, actor string) (WatcherRunReceipt, error) {
	return callTracking(ctx, c, watchersRunMethod, phaseScopeRequest{owner, phase, task, actor}, func(receipt WatcherRunReceipt) bool {
		return receipt.Started >= 0 && receipt.Running >= 0
	}, true)
}
