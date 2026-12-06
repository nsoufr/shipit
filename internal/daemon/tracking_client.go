package daemon

import (
	"bufio"
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"io"
	"net"
	"time"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/tracking"
)

// CreateProject registers a repository's stable project ID.
func (c Client) CreateProject(ctx context.Context, id project.ID, draft tracking.ProjectDraft) (tracking.Project, error) {
	return callTracking(ctx, c, projectCreate, createProjectDraft{projectScope{id}, draft}, validProjectResult, true)
}

// GetProject returns the registered project with id.
func (c Client) GetProject(ctx context.Context, id project.ID) (tracking.Project, error) {
	return callTracking(ctx, c, projectGet, projectScope{id}, validProjectResult, false)
}

// UpdateProject replaces editable project fields at the expected revision.
func (c Client) UpdateProject(ctx context.Context, id project.ID, revision uint64, draft tracking.ProjectDraft) (tracking.Project, error) {
	return callTracking(ctx, c, projectUpdate, projectDraft{projectScope{id}, revision, draft}, validProjectResult, true)
}

// ListProjects reads a page of registered projects in ID order.
func (c Client) ListProjects(ctx context.Context, page tracking.PageRequest) (tracking.Page[tracking.Project], error) {
	return callTracking(ctx, c, projectList, page, validPageResult(validProjectResult), false)
}

// CreateTask records the original report and initial description.
func (c Client) CreateTask(ctx context.Context, owner project.ID, draft tracking.NewTask) (tracking.Task, error) {
	return callTracking(ctx, c, taskCreate, newTaskDraft{projectScope{owner}, draft}, validTaskResult, true)
}

// GetTask returns a task scoped to owner.
func (c Client) GetTask(ctx context.Context, owner project.ID, id tracking.TaskID) (tracking.Task, error) {
	return callTracking(ctx, c, taskGet, taskScope{projectScope{owner}, id}, validTaskResult, false)
}

// UpdateTask replaces editable task fields at the expected revision.
func (c Client) UpdateTask(ctx context.Context, owner project.ID, id tracking.TaskID, revision uint64, draft tracking.TaskDraft) (tracking.Task, error) {
	return callTracking(ctx, c, taskUpdate, taskDraft{taskScope{projectScope{owner}, id}, revision, draft}, validTaskResult, true)
}

// ListTasks reads a page of tasks belonging to owner in ID order.
func (c Client) ListTasks(ctx context.Context, owner project.ID, page tracking.PageRequest) (tracking.Page[tracking.Task], error) {
	return callTracking(ctx, c, taskList, taskPage{projectScope{owner}, page}, validPageResult(validTaskResult), false)
}

func callTracking[P, R any](ctx context.Context, c Client, method string, params P, validResult func(R) bool, mutates bool) (R, error) {
	var zero R
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	message := struct {
		Version int    `json:"version"`
		Method  string `json:"method"`
		Params  P      `json:"params"`
	}{protocolVersion, method, params}
	frame, err := marshalTrackingFrame(message, maxTrackingRequest, ErrRequestTooLarge)
	switch {
	case errors.Is(err, ErrRequestTooLarge):
		return zero, err
	case err != nil:
		return zero, tracking.ErrInvalid
	}
	path, err := c.checkedSocketPath()
	if err != nil {
		return zero, err
	}
	dialer := net.Dialer{Timeout: ioTimeout}
	conn, err := dialer.DialContext(ctx, "unix", path)
	if err != nil {
		return zero, trackingTransportError(ctx, err, false)
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	_ = conn.SetDeadline(time.Now().Add(ioTimeout))
	return exchangeTracking(ctx, conn, frame, validResult, mutates)
}

func exchangeTracking[R any](ctx context.Context, conn io.ReadWriter, frame []byte, validResult func(R) bool, mutates bool) (R, error) {
	var zero R
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	written, err := conn.Write(frame)
	if err != nil {
		// Only a complete frame, including its newline, can dispatch.
		return zero, trackingTransportError(ctx, err, mutates && written == len(frame))
	}
	frame, err = readBoundedFrame(conn, maxTrackingResponse)
	switch {
	case errors.Is(err, bufio.ErrBufferFull), errors.Is(err, io.EOF) && len(frame) != 0:
		return zero, trackingTransportError(ctx, ErrProtocol, mutates)
	case err != nil:
		return zero, trackingTransportError(ctx, err, mutates)
	}

	var reply struct {
		Version int            `json:"version"`
		Result  jsontext.Value `json:"result"`
		Error   jsontext.Value `json:"error"`
	}
	if json.Unmarshal(frame, &reply, json.RejectUnknownMembers(true)) != nil || reply.Version != protocolVersion {
		return zero, trackingTransportError(ctx, ErrProtocol, mutates)
	}
	if reply.Error != nil {
		var code errorCode
		if reply.Result != nil || json.Unmarshal(reply.Error, &code) != nil || remoteErrors[code] == nil {
			return zero, trackingTransportError(ctx, ErrProtocol, mutates)
		}
		err := remoteErrors[code]
		if mutates && (err == ErrResponseTooLarge || err == ErrServer) {
			return zero, errors.Join(ErrUncertainWrite, err)
		}
		return zero, err
	}
	var result R
	if reply.Result.Kind() != '{' || json.Unmarshal(reply.Result, &result, json.RejectUnknownMembers(true), trackingResultDecoders) != nil || !validResult(result) {
		return zero, trackingTransportError(ctx, ErrProtocol, mutates)
	}
	return result, nil
}

func trackingTransportError(ctx context.Context, err error, uncertain bool) error {
	if ctx.Err() != nil {
		err = ctx.Err()
	} else if !errors.Is(err, ErrProtocol) {
		err = errors.Join(ErrUnavailable, err)
	}
	if uncertain {
		return errors.Join(ErrUncertainWrite, err)
	}
	return err
}
