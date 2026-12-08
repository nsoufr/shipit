package daemon

import (
	"context"
	"time"
)

const (
	todoistAuthBegin      = "todoist.auth.begin"
	todoistAuthFlow       = "todoist.auth.flow"
	todoistAuthCancel     = "todoist.auth.cancel"
	todoistAuthStatus     = "todoist.auth.status"
	todoistAuthDisconnect = "todoist.auth.disconnect"
	todoistAuthPersonal   = "todoist.auth.personal"
	todoistAuthRPCBudget  = 4*oauthTimeout + time.Second
)

func isTodoistAuthMethod(method string) bool {
	switch method {
	case todoistAuthBegin, todoistAuthFlow, todoistAuthCancel, todoistAuthStatus, todoistAuthDisconnect, todoistAuthPersonal:
		return true
	default:
		return false
	}
}

type todoistAuthRequest struct {
	Flow string `json:"flow,omitempty"`
}

func (c Client) BeginTodoistLogin(ctx context.Context) (TodoistAuthStatus, error) {
	return c.todoistAuth(ctx, todoistAuthBegin, "")
}

func (c Client) TodoistLoginResult(ctx context.Context, flow string) (TodoistAuthStatus, error) {
	return c.todoistAuth(ctx, todoistAuthFlow, flow)
}

func (c Client) CancelTodoistLogin(ctx context.Context, flow string) (TodoistAuthStatus, error) {
	return c.todoistAuth(ctx, todoistAuthCancel, flow)
}

func (c Client) TodoistAuthStatus(ctx context.Context) (TodoistAuthStatus, error) {
	return c.todoistAuth(ctx, todoistAuthStatus, "")
}

func (c Client) DisconnectTodoist(ctx context.Context) (TodoistAuthStatus, error) {
	return c.todoistAuth(ctx, todoistAuthDisconnect, "")
}

func (c Client) UsePersonalTodoistToken(ctx context.Context) (TodoistAuthStatus, error) {
	return c.todoistAuth(ctx, todoistAuthPersonal, "")
}

func (c Client) todoistAuth(ctx context.Context, method, flow string) (TodoistAuthStatus, error) {
	return callTracking(ctx, c, method, todoistAuthRequest{Flow: flow}, func(s TodoistAuthStatus) bool {
		if s.State == "waiting" && method == todoistAuthBegin {
			return validOAuthFlowID(s.Flow) && s.Authorize != "" && s.Callback != ""
		}
		return s.State != "" && s.Flow == "" && s.Authorize == "" && s.Callback == ""
	}, method != todoistAuthFlow && method != todoistAuthStatus)
}

func dispatchTodoistAuth(ctx context.Context, auth *todoistAuth, req request) (any, errorCode) {
	ctx, cancel := context.WithTimeout(ctx, todoistAuthRPCBudget-time.Second)
	defer cancel()
	return track(ctx, req.Params, func(p todoistAuthRequest) (TodoistAuthStatus, error) {
		if req.Method == todoistAuthFlow || req.Method == todoistAuthCancel {
			if !validOAuthFlowID(p.Flow) {
				return TodoistAuthStatus{}, ErrInvalidRequest
			}
			return auth.flowStatus(p.Flow, req.Method == todoistAuthCancel), nil
		}
		if p.Flow != "" {
			return TodoistAuthStatus{}, ErrInvalidRequest
		}
		switch req.Method {
		case todoistAuthBegin:
			return auth.begin(ctx), nil
		case todoistAuthStatus:
			return auth.status(ctx), nil
		case todoistAuthDisconnect:
			return auth.disconnect(), nil
		default:
			return auth.usePersonalToken(ctx), nil
		}
	})
}
