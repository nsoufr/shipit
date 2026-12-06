package daemon

import (
	"bufio"
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"io"
	"slices"
	"strings"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
	"github.com/contribyard/shipit/internal/tracking"
)

const (
	maxTrackingRequest  = 1 << 20
	maxTrackingResponse = 4 << 20

	projectCreate = "project.create"
	projectGet    = "project.get"
	projectUpdate = "project.update"
	projectList   = "project.list"
	taskCreate    = "task.create"
	taskGet       = "task.get"
	taskUpdate    = "task.update"
	taskList      = "task.list"
)

var (
	// ErrUncertainWrite means a mutation may have committed without a usable reply.
	ErrUncertainWrite   = errors.New("daemon write outcome uncertain")
	ErrInvalidRequest   = errors.New("invalid daemon request")
	ErrRequestTooLarge  = errors.New("daemon request exceeds frame limit")
	ErrResponseTooLarge = errors.New("daemon response exceeds frame limit")
	ErrVersion          = errors.New("unsupported daemon protocol version")
	ErrUnknownMethod    = errors.New("unknown daemon method")
	ErrServer           = errors.New("daemon operation failed")
)

type errorCode string

const (
	codeInvalidRequest     errorCode = "invalid_request"
	codeRequestTooLarge    errorCode = "request_too_large"
	codeResponseTooLarge   errorCode = "response_too_large"
	codeUnsupportedVersion errorCode = "unsupported_version"
	codeUnknownMethod      errorCode = "unknown_method"
	codeInvalidInput       errorCode = "invalid_input"
	codeNotFound           errorCode = "not_found"
	codeConflict           errorCode = "conflict"
	codeCorruptStore       errorCode = "corrupt_store"
	codeInternal           errorCode = "internal_error"
)

var remoteErrors = map[errorCode]error{
	codeInvalidRequest:     ErrInvalidRequest,
	codeRequestTooLarge:    ErrRequestTooLarge,
	codeResponseTooLarge:   ErrResponseTooLarge,
	codeUnsupportedVersion: ErrVersion,
	codeUnknownMethod:      ErrUnknownMethod,
	codeInvalidInput:       tracking.ErrInvalid,
	codeNotFound:           tracking.ErrNotFound,
	codeConflict:           tracking.ErrConflict,
	codeCorruptStore:       store.ErrCorrupt,
	codeInternal:           ErrServer,
}

type projectScope struct {
	ProjectID project.ID `json:"project_id"`
}

type taskScope struct {
	projectScope
	TaskID tracking.TaskID `json:"task_id"`
}

type projectDraft struct {
	projectScope
	Revision uint64 `json:"revision"`
	tracking.ProjectDraft
}

type createProjectDraft struct {
	projectScope
	tracking.ProjectDraft
}

type taskDraft struct {
	taskScope
	Revision uint64 `json:"revision"`
	tracking.TaskDraft
}

type newTaskDraft struct {
	projectScope
	tracking.NewTask
}

type taskPage struct {
	projectScope
	tracking.PageRequest
}

// Short requests retain the original 4096-byte framing. Before reading a
// longer frame, identify a tracking method in the bounded first chunk.
func readRequestFrame(r io.Reader) ([]byte, error) {
	reader := bufio.NewReaderSize(r, maxFrame)
	prefix, err := reader.ReadSlice('\n')
	if !errors.Is(err, bufio.ErrBufferFull) || !trackingPrefix(prefix) {
		return prefix, err
	}
	frame := bytes.Clone(prefix)
	rest, err := readBoundedFrame(reader, maxTrackingRequest-len(frame))
	if errors.Is(err, bufio.ErrBufferFull) {
		return nil, ErrRequestTooLarge
	}
	return append(frame, rest...), err
}

func trackingPrefix(prefix []byte) bool {
	decoder := jsontext.NewDecoder(bytes.NewReader(prefix))
	token, err := decoder.ReadToken()
	if err != nil || token.Kind() != '{' {
		return false
	}
	for decoder.PeekKind() == '"' {
		name, err := decoder.ReadToken()
		if err != nil {
			return false
		}
		if name.String() == "method" {
			method, err := decoder.ReadToken()
			if err != nil {
				return false
			}
			switch method.String() {
			case projectCreate, projectGet, projectUpdate, projectList, taskCreate, taskGet, taskUpdate, taskList:
				return true
			default:
				return false
			}
		}
		if _, err := decoder.ReadValue(); err != nil {
			return false
		}
	}
	return false
}

func readBoundedFrame(r io.Reader, limit int) ([]byte, error) {
	frame, err := bufio.NewReader(io.LimitReader(r, int64(limit))).ReadBytes('\n')
	if errors.Is(err, io.EOF) && len(frame) == limit {
		return frame, bufio.ErrBufferFull
	}
	return frame, err
}

func marshalTrackingFrame(value any, limit int, limitError error) ([]byte, error) {
	buffer := frameBuffer{remaining: limit - 1, limitError: limitError}
	if err := json.MarshalWrite(&buffer, value, json.FormatNilSliceAsNull(true)); err != nil {
		return nil, err
	}
	return append(buffer.data.Bytes(), '\n'), nil
}

// Buffer only a complete, bounded frame so a size or codec failure can be
// reported without first sending a partial JSON reply.
type frameBuffer struct {
	data       bytes.Buffer
	remaining  int
	limitError error
}

func (b *frameBuffer) Write(p []byte) (int, error) {
	if len(p) > b.remaining {
		return 0, b.limitError
	}
	b.remaining -= len(p)
	return b.data.Write(p)
}

func writeTrackingReply(w io.Writer, reply response) {
	frame, err := marshalTrackingFrame(reply, maxTrackingResponse, ErrResponseTooLarge)
	if err != nil {
		code := codeInternal
		if errors.Is(err, ErrResponseTooLarge) {
			code = codeResponseTooLarge
		}
		_ = writeFrame(w, response{Version: protocolVersion, Error: code})
		return
	}
	_, _ = w.Write(frame)
}

func dispatchTracking(ctx context.Context, local *tracking.Local, req request) (any, errorCode) {
	switch req.Method {
	case projectCreate:
		return track(ctx, req.Params, func(p createProjectDraft) (tracking.Project, error) {
			return local.CreateProject(p.ProjectID, p.ProjectDraft)
		})
	case projectGet:
		return track(ctx, req.Params, func(p projectScope) (tracking.Project, error) {
			return local.GetProject(p.ProjectID)
		})
	case projectUpdate:
		return track(ctx, req.Params, func(p projectDraft) (tracking.Project, error) {
			return local.UpdateProject(p.ProjectID, p.Revision, p.ProjectDraft)
		})
	case projectList:
		return track(ctx, req.Params, local.ListProjects)
	case taskCreate:
		return track(ctx, req.Params, func(p newTaskDraft) (tracking.Task, error) {
			return local.CreateTask(p.ProjectID, p.NewTask)
		})
	case taskGet:
		return track(ctx, req.Params, func(p taskScope) (tracking.Task, error) {
			return local.GetTask(p.ProjectID, p.TaskID)
		})
	case taskUpdate:
		return track(ctx, req.Params, func(p taskDraft) (tracking.Task, error) {
			return local.UpdateTask(p.ProjectID, p.TaskID, p.Revision, p.TaskDraft)
		})
	case taskList:
		return track(ctx, req.Params, func(p taskPage) (tracking.Page[tracking.Task], error) {
			return local.ListTasks(p.ProjectID, p.PageRequest)
		})
	default:
		return nil, codeUnknownMethod
	}
}

func track[P, R any](ctx context.Context, raw jsontext.Value, execute func(P) (R, error)) (any, errorCode) {
	var params P
	if !validParams(raw) || json.Unmarshal(raw, &params, json.RejectUnknownMembers(true)) != nil {
		return nil, codeInvalidRequest
	}
	if ctx.Err() != nil {
		return nil, codeInternal
	}
	result, err := execute(params)
	switch {
	case err == nil:
		return result, ""
	case errors.Is(err, tracking.ErrInvalid):
		return nil, codeInvalidInput
	case errors.Is(err, tracking.ErrNotFound):
		return nil, codeNotFound
	case errors.Is(err, tracking.ErrConflict):
		return nil, codeConflict
	case errors.Is(err, store.ErrCorrupt):
		return nil, codeCorruptStore
	default:
		return nil, codeInternal
	}
}

func validParams(raw jsontext.Value) bool {
	if raw.Kind() != '{' {
		return false
	}
	// The envelope decoder already validates JSON syntax. Check each
	// parameter before unmarshaling into Go fields, where null could turn
	// into a valid-looking zero value.
	decoder := jsontext.NewDecoder(bytes.NewReader(raw))
	_, _ = decoder.ReadToken()
	for decoder.PeekKind() == '"' {
		_, _ = decoder.ReadToken()
		if decoder.PeekKind() == 'n' {
			return false
		}
		_, _ = decoder.ReadValue()
	}
	return true
}

func validProjectResult(p tracking.Project) bool {
	return p.ID.Valid() && strings.TrimSpace(p.Name) != "" && p.Revision != 0 &&
		!p.CreatedAt.IsZero() && !p.UpdatedAt.Before(p.CreatedAt)
}

func validTaskResult(t tracking.Task) bool {
	_, err := hex.DecodeString(string(t.ID))
	return err == nil && len(t.ID) == 32 && string(t.ID) == strings.ToLower(string(t.ID)) &&
		t.ProjectID.Valid() && strings.TrimSpace(t.Title) != "" && t.Priority >= tracking.P1 && t.Priority <= tracking.P4 &&
		t.Phase != "" && t.Status != "" && t.Revision != 0 &&
		!t.CreatedAt.IsZero() && !t.UpdatedAt.Before(t.CreatedAt)
}

var trackingResultDecoders = json.WithUnmarshalers(json.UnmarshalFunc(decodeTaskResult))

func decodeTaskResult(data []byte, task *tracking.Task) error {
	// The report is mandatory even when it is empty, including in list results.
	type taskFields tracking.Task
	var reply struct {
		taskFields
		OriginalReport *string `json:"original_report"`
	}
	if err := json.Unmarshal(data, &reply, json.RejectUnknownMembers(true)); err != nil {
		return err
	}
	if reply.OriginalReport == nil {
		return ErrProtocol
	}
	*task = tracking.Task(reply.taskFields)
	task.OriginalReport = *reply.OriginalReport
	return nil
}

func validPageResult[T any](validItem func(T) bool) func(tracking.Page[T]) bool {
	return func(page tracking.Page[T]) bool {
		return page.Items != nil && len(page.Items) <= tracking.MaxPageSize && !slices.ContainsFunc(page.Items, func(item T) bool {
			return !validItem(item)
		})
	}
}
