package daemon

import (
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"log"
	"sync"
	"time"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/tracking"
)

const (
	tadInspect = "tad.inspect"
	tadPublish = "tad.publish"
	tadDecide  = "tad.decide"
	tadHistory = "tad.history"
)

type tadScheduleRequest struct {
	taskScope
	Schedule string `json:"schedule_id,omitempty"`
}

type tadPlanRequest struct {
	taskScope
	TaskRevision uint64  `json:"task_revision"`
	PlanVersion  *uint64 `json:"plan_version"`
	tracking.TADPlanInput
}

type tadWindowRequest struct {
	tadScheduleRequest
	Window int `json:"window"`
}

type tadDecisionRequest struct {
	tadWindowRequest
	tracking.TADDecisionInput
}

type tadHistoryRequest struct {
	tadWindowRequest
	tracking.PageRequest
}

func (c Client) InspectTAD(ctx context.Context, owner project.ID, task tracking.TaskID, schedule string) (tracking.TADView, error) {
	p := tadScheduleRequest{taskScope{projectScope{owner}, task}, schedule}
	return callTracking(ctx, c, tadInspect, p, func(v tracking.TADView) bool {
		return v.Valid() && v.ProjectID == owner && v.TaskID == task &&
			(schedule == "" || v.Schedule != nil && v.Schedule.ID == schedule)
	}, false)
}

func (c Client) PublishTADPlan(ctx context.Context, owner project.ID, task tracking.TaskID, taskRevision, planVersion uint64,
	input tracking.TADPlanInput) (tracking.TADPlan, error) {
	p := tadPlanRequest{taskScope{projectScope{owner}, task}, taskRevision, &planVersion, input}
	return callTracking(ctx, c, tadPublish, p, func(v tracking.TADPlan) bool {
		return v.Valid() && v.ProjectID == owner && v.TaskID == task && v.TaskRevision == taskRevision &&
			v.Version == planVersion+1 && v.TADPlanInput.Matches(input)
	}, true)
}

func (c Client) DecideTAD(ctx context.Context, owner project.ID, task tracking.TaskID, schedule string, window int,
	input tracking.TADDecisionInput) (tracking.TADDecision, error) {
	p := tadDecisionRequest{tadWindowRequest{tadScheduleRequest{taskScope{projectScope{owner}, task}, schedule}, window}, input}
	return callTracking(ctx, c, tadDecide, p, func(v tracking.TADDecision) bool {
		return validTADDecision(v, p.tadWindowRequest) && v.Action == input.Action && v.Actor == input.Actor &&
			v.Revision == input.Revision && v.At.Equal(input.At)
	}, true)
}

func validTADDecision(v tracking.TADDecision, p tadWindowRequest) bool {
	return v.Valid() && v.ProjectID == p.ProjectID && v.TaskID == p.TaskID && v.ScheduleID == p.Schedule && v.Window == p.Window
}

func (c Client) ListTADDecisions(ctx context.Context, owner project.ID, task tracking.TaskID, schedule string, window int,
	page tracking.PageRequest) (tracking.Page[tracking.TADDecision], error) {
	p := tadHistoryRequest{tadWindowRequest{tadScheduleRequest{taskScope{projectScope{owner}, task}, schedule}, window}, page}
	return callTracking(ctx, c, tadHistory, p, func(v tracking.Page[tracking.TADDecision]) bool {
		after, limit, err := tracking.TADHistoryBounds(owner, task, schedule, window, page)
		if err != nil || len(v.Items) > limit || v.Items == nil {
			return false
		}
		for _, item := range v.Items {
			if !validTADDecision(item, p.tadWindowRequest) || item.Version != after+1 {
				return false
			}
			after = item.Version
		}
		if v.NextCursor == "" {
			return true
		}
		next, _, err := tracking.TADHistoryBounds(owner, task, schedule, window, tracking.PageRequest{Cursor: v.NextCursor})
		return err == nil && len(v.Items) == limit && next == after
	}, false)
}

func isTADMethod(method string) bool {
	switch method {
	case tadInspect, tadPublish, tadDecide, tadHistory:
		return true
	default:
		return false
	}
}

var tadTimeDecoder = json.WithUnmarshalers(json.UnmarshalFunc(tracking.UnmarshalTADTime))

func decodeTADDecisionRequest(data []byte, p *tadDecisionRequest) error {
	type fields tadDecisionRequest
	return json.Unmarshal(data, (*fields)(p), json.RejectUnknownMembers(true), tadTimeDecoder)
}

func decodeTADResult[T any](data []byte, target *T) error {
	if !inboxObject(jsontext.Value(data)) {
		return ErrProtocol
	}
	return json.Unmarshal(data, target, json.RejectUnknownMembers(true), tadTimeDecoder)
}

func dispatchTAD(ctx context.Context, local *tracking.Local, cfg Config, r request) (any, errorCode) {
	if !inboxObject(r.Params) {
		return nil, codeInvalidRequest
	}
	switch r.Method {
	case tadInspect:
		return track(ctx, r.Params, func(p tadScheduleRequest) (tracking.TADView, error) {
			view, err := local.InspectTAD(p.ProjectID, p.TaskID, p.Schedule)
			if err == nil && view.Schedule != nil && view.BlockedReason == "" && view.ExecutionGap == "" {
				settings, configErr := tadSettings(cfg.ConfigFile)
				if configErr != nil {
					view.ExecutionGap = "Restore the daemon configuration to enable monitoring."
				} else {
					_, _, view.ExecutionGap = tadRoute(local, settings, p.ProjectID, *view.Schedule)
				}
			}
			return view, err
		})
	case tadPublish:
		return track(ctx, r.Params, func(p tadPlanRequest) (tracking.TADPlan, error) {
			if p.PlanVersion == nil {
				return tracking.TADPlan{}, tracking.ErrInvalid
			}
			settings, err := tadSettings(cfg.ConfigFile)
			if err != nil {
				return tracking.TADPlan{}, err
			}
			return local.PublishTADPlan(p.ProjectID, p.TaskID, p.TaskRevision, *p.PlanVersion, p.TADPlanInput, settings)
		})
	case tadDecide:
		return track(ctx, r.Params, func(p tadDecisionRequest) (tracking.TADDecision, error) {
			return local.DecideTAD(p.ProjectID, p.TaskID, p.Schedule, p.Window, p.TADDecisionInput)
		})
	default: // tadHistory
		return track(ctx, r.Params, func(p tadHistoryRequest) (tracking.Page[tracking.TADDecision], error) {
			return local.ListTADDecisions(p.ProjectID, p.TaskID, p.Schedule, p.Window, p.PageRequest)
		})
	}
}

func tadSettings(path string) (config.Config, error) {
	if path == "" {
		return config.Config{}, nil
	}
	return config.Load(path)
}

type tadWorker struct {
	builder
	local      *tracking.Local
	configFile string
	startup    time.Time
}

func (w *tadWorker) sweep(ctx context.Context) error {
	_, err := w.reconcileTADSchedule(ctx)
	return err
}

func (w *tadWorker) reconcileTADSchedule(ctx context.Context) (config.Config, error) {
	settings, err := tadSettings(w.configFile)
	if err != nil {
		return config.Config{}, err
	}
	if err := w.local.ReconcileTAD(ctx, w.startup, settings); err != nil {
		return config.Config{}, err
	}
	w.startup = time.Time{}
	return settings, nil
}

func (w *tadWorker) loop(ctx context.Context) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	var attempts sync.WaitGroup
	defer attempts.Wait()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			if err := w.tick(ctx, &attempts); err != nil && ctx.Err() == nil {
				log.Print("shipit: TAD scheduling could not read or update local state")
			}
		}
	}
}
