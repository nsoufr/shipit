package daemon

import (
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/tracking"
)

const (
	tadInspect = "tad.inspect"
	tadHistory = "tad.history"
)

type tadScheduleRequest struct {
	taskScope
	Schedule string `json:"schedule_id,omitempty"`
}

type tadWindowRequest struct {
	tadScheduleRequest
	Window int `json:"window"`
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
	return method == tadInspect || method == tadHistory
}

var tadTimeDecoder = json.WithUnmarshalers(json.UnmarshalFunc(tracking.UnmarshalTADTime))

func decodeTADResult[T any](data []byte, target *T) error {
	if !inboxObject(jsontext.Value(data)) {
		return ErrProtocol
	}
	return json.Unmarshal(data, target, json.RejectUnknownMembers(true), tadTimeDecoder)
}

func dispatchTADHistory(ctx context.Context, local *tracking.Local, r request) (any, errorCode) {
	if !inboxObject(r.Params) {
		return nil, codeInvalidRequest
	}
	if r.Method == tadInspect {
		return track(ctx, r.Params, func(p tadScheduleRequest) (tracking.TADView, error) {
			return local.InspectTAD(p.ProjectID, p.TaskID, p.Schedule)
		})
	}
	return track(ctx, r.Params, func(p tadHistoryRequest) (tracking.Page[tracking.TADDecision], error) {
		return local.ListTADDecisions(p.ProjectID, p.TaskID, p.Schedule, p.Window, p.PageRequest)
	})
}
