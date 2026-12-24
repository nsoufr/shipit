package daemon

import (
	"bufio"
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"io"
	"net"
	"os"
	"time"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/tracking"
)

// CreateProject registers a repository's stable project ID.
func (c Client) CreateProject(ctx context.Context, id project.ID, draft tracking.ProjectDraft) (tracking.Project, error) {
	return callTracking(ctx, c, projectCreate, createProjectDraft{projectScope{id}, draft}, func(p tracking.Project) bool {
		return p.ID == id && p.Revision == 1 && p.Valid()
	}, true)
}

// GetProject returns the registered project with id.
func (c Client) GetProject(ctx context.Context, id project.ID) (tracking.Project, error) {
	return callTracking(ctx, c, projectGet, projectScope{id}, func(p tracking.Project) bool {
		return p.ID == id && p.Valid()
	}, false)
}

// UpdateProject replaces editable project fields at the expected revision.
func (c Client) UpdateProject(ctx context.Context, id project.ID, revision uint64, draft tracking.ProjectDraft) (tracking.Project, error) {
	return callTracking(ctx, c, projectUpdate, projectDraft{projectScope{id}, revision, draft}, func(p tracking.Project) bool {
		return p.ID == id && updatedRevision(revision, p.Revision) && p.Valid()
	}, true)
}

// ListProjects reads a page of registered projects in ID order.
func (c Client) ListProjects(ctx context.Context, page tracking.PageRequest) (tracking.Page[tracking.Project], error) {
	limit, err := page.EffectiveLimit()
	if err != nil {
		return tracking.Page[tracking.Project]{}, err
	}
	valid := validPageResult(limit, page.Cursor, tracking.Project.Valid, func(p tracking.Project) project.ID { return p.ID })
	return callTracking(ctx, c, projectList, page, valid, false)
}

// GetProjectRepository reads the Git common directory registered for a
// project. It may no longer exist: callers verify it before use.
func (c Client) GetProjectRepository(ctx context.Context, id project.ID) (tracking.ProjectRepository, error) {
	return callTracking(ctx, c, projectRepositoryGet, projectScope{id}, func(r tracking.ProjectRepository) bool {
		return r.ProjectID == id && r.Valid()
	}, false)
}

// CreateTask records the original report and initial description.
func (c Client) CreateTask(ctx context.Context, owner project.ID, draft tracking.NewTask) (tracking.Task, error) {
	return callTracking(ctx, c, taskCreate, newTaskDraft{projectScope{owner}, draft}, func(t tracking.Task) bool {
		return t.ProjectID == owner && t.Revision == 1 && t.Valid() && t.PRURL == draft.PRURL &&
			(draft.Phase == "" || t.Phase == draft.Phase)
	}, true)
}

// GetTask returns a task scoped to owner.
func (c Client) GetTask(ctx context.Context, owner project.ID, id tracking.TaskID) (tracking.Task, error) {
	return callTracking(ctx, c, taskGet, taskScope{projectScope{owner}, id}, func(t tracking.Task) bool {
		return t.ProjectID == owner && t.ID == id && t.Valid()
	}, false)
}

// UpdateTask replaces editable task fields at the expected revision.
func (c Client) UpdateTask(ctx context.Context, owner project.ID, id tracking.TaskID, revision uint64, draft tracking.TaskDraft) (tracking.Task, error) {
	return callTracking(ctx, c, taskUpdate, taskDraft{taskScope{projectScope{owner}, id}, revision, draft}, func(t tracking.Task) bool {
		return t.ProjectID == owner && t.ID == id && updatedRevision(revision, t.Revision) && t.Valid() && (draft.PRURL == nil || t.PRURL == *draft.PRURL)
	}, true)
}

// ListTasks reads a page of tasks belonging to owner in ID order.
func (c Client) ListTasks(ctx context.Context, owner project.ID, page tracking.PageRequest) (tracking.Page[tracking.Task], error) {
	limit, err := page.EffectiveLimit()
	if err != nil || !owner.Valid() {
		return tracking.Page[tracking.Task]{}, tracking.ErrInvalid
	}
	validItem := func(t tracking.Task) bool { return t.ProjectID == owner && t.Valid() }
	valid := validPageResult(limit, page.Cursor, validItem, func(t tracking.Task) tracking.TaskID { return t.ID })
	return callTracking(ctx, c, taskList, taskPage{projectScope{owner}, page}, valid, false)
}

func updatedRevision(expected, actual uint64) bool {
	return expected != 0 && actual > expected && actual-expected == 1
}

func callTracking[P, R any](ctx context.Context, c Client, method string, params P, validResult func(R) bool, mutates bool) (R, error) {
	var zero R
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	frame, err := trackingRequest(method, params)
	if err != nil {
		return zero, err
	}
	conn, err := c.dialTracking(ctx)
	if err != nil {
		return zero, err
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	timeout := ioTimeout
	switch {
	case isTodoistAuthMethod(method):
		timeout = todoistAuthRPCBudget
	case method == changeWaitMethod:
		timeout = changeWaitTimeout + ioTimeout
	case isDispatchMethod(method):
		timeout = dispatchBudget
	}
	_ = conn.SetDeadline(time.Now().Add(timeout))
	return exchangeTracking(ctx, conn, frame, method, validResult, mutates)
}

func trackingRequest(method string, params any) ([]byte, error) {
	message := struct {
		Version    int    `json:"version"`
		Method     string `json:"method"`
		Params     any    `json:"params"`
		Credential string `json:"credential,omitempty"`
	}{protocolVersion, method, params, os.Getenv(FlowLeaseEnv)}
	frame, err := marshalTrackingFrame(message, maxTrackingRequest, ErrRequestTooLarge)
	if err != nil && !errors.Is(err, ErrRequestTooLarge) {
		return nil, tracking.ErrInvalid
	}
	return frame, err
}

func (c Client) dialTracking(ctx context.Context) (*net.UnixConn, error) {
	path, err := c.checkedSocketPath()
	if err != nil {
		return nil, err
	}
	dialer := net.Dialer{Timeout: ioTimeout}
	conn, err := dialer.DialContext(ctx, "unix", path)
	if err != nil {
		return nil, trackingTransportError(ctx, err, false)
	}
	return conn.(*net.UnixConn), nil
}

func exchangeTracking[R any](ctx context.Context, conn io.ReadWriter, frame []byte, method string, validResult func(R) bool, mutates bool) (R, error) {
	var zero R
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	written, err := conn.Write(frame)
	if err != nil {
		// Only a complete frame, including its newline, can dispatch.
		return zero, trackingTransportError(ctx, err, mutates && written == len(frame))
	}
	return readTrackingResult(ctx, bufio.NewReaderSize(conn, maxFrame), method, validResult, mutates)
}

func readTrackingFrame(ctx context.Context, reader *bufio.Reader, limit int, uncertain bool) ([]byte, error) {
	frame, err := readBoundedFrame(reader, limit)
	switch {
	case errors.Is(err, bufio.ErrBufferFull), errors.Is(err, io.EOF) && len(frame) != 0:
		return nil, trackingTransportError(ctx, ErrProtocol, uncertain)
	case err != nil:
		return nil, trackingTransportError(ctx, err, uncertain)
	}
	return frame, nil
}

type trackingReply struct {
	Version int            `json:"version"`
	Result  jsontext.Value `json:"result"`
	Error   jsontext.Value `json:"error"`
}

func decodeTrackingReply(frame []byte, method string, uncertain bool) (trackingReply, error) {
	var reply trackingReply
	if json.Unmarshal(frame, &reply, json.RejectUnknownMembers(true)) != nil || reply.Version != protocolVersion {
		return trackingReply{}, trackingOutcomeError(ErrProtocol, uncertain)
	}
	if reply.Error != nil {
		var code errorCode
		if reply.Result != nil || json.Unmarshal(reply.Error, &code) != nil ||
			(isInboxMethod(method) || isProjectExecutionMethod(method) || method == projectOnboard) && !localMetadataErrorAllowed(code, uncertain) {
			return trackingReply{}, trackingOutcomeError(ErrProtocol, uncertain)
		}
		err := remoteErrors[code]
		if method == sessionOpen && nativeRemoteErrors[code] != nil {
			err = nativeRemoteErrors[code]
		}
		if err == nil {
			return trackingReply{}, trackingOutcomeError(ErrProtocol, uncertain)
		}
		return trackingReply{}, trackingOutcomeError(err, uncertain && (err == ErrResponseTooLarge || err == ErrServer))
	}
	return reply, nil
}

func readTrackingResult[R any](ctx context.Context, reader *bufio.Reader, method string, validResult func(R) bool, uncertain bool) (R, error) {
	var zero R
	frame, err := readTrackingFrame(ctx, reader, trackingResponseLimit(method), uncertain)
	if err != nil {
		return zero, err
	}
	reply, err := decodeTrackingReply(frame, method, uncertain)
	if err != nil {
		return zero, err
	}

	var result R
	if reply.Result.Kind() != '{' || json.Unmarshal(reply.Result, &result, json.RejectUnknownMembers(true), trackingResultDecoders) != nil || !validResult(result) {
		return zero, trackingOutcomeError(ErrProtocol, uncertain)
	}
	return result, nil
}

func trackingTransportError(ctx context.Context, err error, uncertain bool) error {
	if ctx.Err() != nil {
		err = ctx.Err()
	} else if !errors.Is(err, ErrProtocol) {
		err = errors.Join(ErrUnavailable, err)
	}
	return trackingOutcomeError(err, uncertain)
}

func trackingOutcomeError(err error, uncertain bool) error {
	if uncertain {
		return errors.Join(ErrUncertainWrite, err)
	}
	return err
}
