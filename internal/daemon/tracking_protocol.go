package daemon

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"io"
	"time"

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

// projectRepositoryGet reads the Git common directory registered for a project.
const projectRepositoryGet = "project.repository.get"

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
	// Specific return-to-shaping preconditions for a failed investigation.
	codeInvestigationUnconfirmed errorCode = "investigation_unconfirmed"
	codeInvestigationMismatch    errorCode = "investigation_mismatch"
	// Specific refusals of an operator's release of an interrupted claim.
	codeClaimRunMismatch     errorCode = "claim_run_mismatch"
	codeClaimInboxUnresolved errorCode = "claim_inbox_unresolved"
	codeCycle                errorCode = "cycle"
	codeTransition           errorCode = "transition"
	codeCorruptStore         errorCode = "corrupt_store"
	codeMetricsLimit         errorCode = "metrics_evidence_limit"
	codeDailyCalendar        errorCode = "daily_calendar"
	codeInvalidTransfer      errorCode = "invalid_transfer"
	codeArtifactTooLarge     errorCode = "artifact_too_large"
	codeArtifactContent      errorCode = "artifact_content"
	codeInternal             errorCode = "internal_error"
)

var remoteErrors = map[errorCode]error{
	codeInvalidRequest:           ErrInvalidRequest,
	codeRequestTooLarge:          ErrRequestTooLarge,
	codeResponseTooLarge:         ErrResponseTooLarge,
	codeUnsupportedVersion:       ErrVersion,
	codeUnknownMethod:            ErrUnknownMethod,
	codeInvalidInput:             tracking.ErrInvalid,
	codeNotFound:                 tracking.ErrNotFound,
	codeConflict:                 tracking.ErrConflict,
	codeInvestigationUnconfirmed: tracking.ErrInvestigationUnconfirmed,
	codeInvestigationMismatch:    tracking.ErrInvestigationMismatch,
	codeClaimRunMismatch:         tracking.ErrClaimRunMismatch,
	codeClaimInboxUnresolved:     tracking.ErrClaimInboxUnresolved,
	"decision_revision":          tracking.ErrDecisionRevision,
	"decision_stopped":           tracking.ErrDecisionStopped,
	"decision_state":             tracking.ErrDecisionState,
	"decision_plan":              tracking.ErrDecisionPlan,
	"decision_plan_stale":        tracking.ErrDecisionPlanHead,
	"decision_pr":                tracking.ErrDecisionPR,
	"decision_claim_held":        tracking.ErrDecisionClaim,
	"decision_delivered":         tracking.ErrDecisionDelivered,
	"decision_children":          tracking.ErrDecisionChildren,
	"claim_not_held":             tracking.ErrClaimNotHeld,
	"claim_release_recorded":     tracking.ErrClaimReleaseRecorded,
	codeCycle:                    tracking.ErrCycle,
	codeTransition:               tracking.ErrTransition,
	codeCorruptStore:             store.ErrCorrupt,
	codeMetricsLimit:             tracking.ErrMetricsEvidenceLimit,
	codeDailyCalendar:            tracking.ErrDailyCalendar,
	codeInvalidTransfer:          ErrInvalidTransfer,
	codeArtifactTooLarge:         ErrArtifactTooLarge,
	codeArtifactContent:          tracking.ErrArtifactContent,
	codeInternal:                 ErrServer,
	codePRBinding:                ErrPRBinding,
	codeProbeRoute:               ErrProbeRoute,
	codeProbeSource:              ErrProbeSource,
	codeProbeCapacity:            tracking.ErrReservationCapacity,
	codePhaseCapacity:            ErrPhaseCapacity,
	codePRProvider:               ErrPRProvider,
}

// decisionRefusals name why a decision or claim release was refused, each
// with its own wire code. Each still wraps the conflict or transition class.
var decisionRefusals = []struct {
	code errorCode
	err  error
}{
	{"decision_revision", tracking.ErrDecisionRevision},
	{"decision_stopped", tracking.ErrDecisionStopped},
	{"decision_state", tracking.ErrDecisionState},
	{"decision_plan", tracking.ErrDecisionPlan},
	{"decision_plan_stale", tracking.ErrDecisionPlanHead},
	{"decision_pr", tracking.ErrDecisionPR},
	{"decision_claim_held", tracking.ErrDecisionClaim},
	{"decision_delivered", tracking.ErrDecisionDelivered},
	{"decision_children", tracking.ErrDecisionChildren},
	{"claim_not_held", tracking.ErrClaimNotHeld},
	{"claim_release_recorded", tracking.ErrClaimReleaseRecorded},
}

func decisionRefusal(err error) errorCode {
	for _, refusal := range decisionRefusals {
		if errors.Is(err, refusal.err) {
			return refusal.code
		}
	}
	return ""
}

func localMetadataErrorAllowed(code errorCode, mutates bool) bool {
	switch code {
	case codeInvalidRequest, codeRequestTooLarge, codeResponseTooLarge, codeUnsupportedVersion, codeUnknownMethod,
		codeInvalidInput, codeNotFound, codeCorruptStore, codeInternal:
		return true
	case codeConflict:
		return mutates
	default:
		return false
	}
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
func readRequestFrame(reader *bufio.Reader) ([]byte, error) {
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
			case projectOnboard, projectCreate, projectGet, projectUpdate, projectList, projectRepositoryGet, taskCreate, taskGet, taskUpdate, taskList, taskSplit, cardMove, cardReport,
				commentAdd, commentGet, commentList, artifactCreate, artifactAppend, artifactGetVersion, artifactList, artifactListVersions, artifactExport,
				relationshipAttach, relationshipDetach, relationshipReparent, dependencyAdd, dependencyRemove, relationshipGet,
				externalReviewCreate, workflowStep, prObserve, decisionRecord, decisionGet, decisionList, decisionReleaseClaim:
				return true
			default:
				return isInboxMethod(method.String()) || isProjectExecutionMethod(method.String()) || isTADMethod(method.String())
			}
		}
		if _, err := decoder.ReadValue(); err != nil {
			return false
		}
	}
	return false
}

// Use the caller's buffer so bytes prefetched after a stream header survive.
func readBoundedFrame(reader *bufio.Reader, limit int) ([]byte, error) {
	var frame []byte
	for {
		part, err := reader.ReadSlice('\n')
		if len(part) > limit-len(frame) || err != nil && len(part) == limit-len(frame) {
			return nil, bufio.ErrBufferFull
		}
		frame = append(frame, part...)
		if !errors.Is(err, bufio.ErrBufferFull) {
			return frame, err
		}
	}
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

func trackingResponseLimit(method string) int {
	switch method {
	case inboxList:
		return maxInboxListResponse
	case sessionOpen, sessionStatus:
		return maxFrame
	}
	return maxTrackingResponse
}

func writeTrackingReply(w io.Writer, reply response, limit int) error {
	frame, err := marshalTrackingFrame(reply, limit, ErrResponseTooLarge)
	if err != nil {
		code := codeInternal
		if errors.Is(err, ErrResponseTooLarge) {
			code = codeResponseTooLarge
		}
		return errors.Join(err, writeFrame(w, response{Version: protocolVersion, Error: code}))
	}
	_, err = w.Write(frame)
	return err
}

func dispatchTracking(ctx context.Context, local *tracking.Local, req request, configs ...Config) (any, errorCode) {
	if isInboxMethod(req.Method) {
		return dispatchInbox(ctx, local, req)
	}
	if isProjectExecutionMethod(req.Method) {
		return dispatchProjectExecution(ctx, local, req)
	}
	var configFile string
	if len(configs) != 0 {
		configFile = configs[0].ConfigFile
	}
	switch req.Method {
	case cardMove, cardReport:
		return dispatchCard(ctx, local, configFile, req)
	case autopilotToggle:
		return dispatchAutopilot(ctx, local, configFile, req)
	case flowShow, flowAccept:
		return dispatchFlow(ctx, local, configFile, req)
	case overviewMethod:
		return track(ctx, req.Params, func(q tracking.OverviewRequest) (tracking.OverviewSnapshot, error) {
			base, _ := configuredFlow(configFile, q.ProjectID)
			current, err := local.CurrentFlow(base)
			if err != nil {
				return tracking.OverviewSnapshot{}, err
			}
			if current.Source == "default" {
				return local.Overview(ctx, q)
			}
			return local.OverviewWithFlow(ctx, q, current.Definition)
		})
	case metricsQueryMethod:
		return dispatchMetrics(ctx, local, configFile, req)
	case usageRunsMethod:
		var cfg Config
		if len(configs) != 0 {
			cfg = configs[0]
		}
		return dispatchUsageRuns(ctx, local, cfg.DataDir, req)
	case dailyQuery, dailyPublished, dailyScheduleGet, dailyScheduleChange:
		return dispatchDailyReport(ctx, local, configFile, req)
	case tadInspect, tadPublish, tadDecide, tadHistory:
		var cfg Config
		if len(configs) != 0 {
			cfg = configs[0]
		}
		return dispatchTAD(ctx, local, cfg, req)
	case prReviewMethod, prMergeMethod:
		var cfg Config
		if len(configs) != 0 {
			cfg = configs[0]
		}
		if req.Method == prMergeMethod {
			return dispatchMerge(ctx, local, cfg, req)
		}
		return dispatchPRReview(ctx, local, cfg, req)
	case sessionStatus:
		return track(ctx, req.Params, func(p taskScope) (tracking.NativeStatus, error) {
			return local.GetNativeStatus(p.ProjectID, p.TaskID)
		})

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
	case projectRepositoryGet:
		return track(ctx, req.Params, func(p projectScope) (tracking.ProjectRepository, error) {
			return local.GetProjectRepository(p.ProjectID)
		})
	case taskCreate:
		return track(ctx, req.Params, func(p newTaskDraft) (tracking.Task, error) {
			// A broken user config must not prevent local recovery and
			// intake on the default or last accepted repository flow.
			view, _ := configuredFlow(configFile, p.ProjectID)
			return local.CreateFlowTask(view, p.NewTask)
		})
	case taskSplit:
		return track(ctx, req.Params, func(p splitParams) (tracking.SplitReceipt, error) {
			return local.SplitTask(p.ProjectID, p.SplitInput)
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
	case relationshipAttach, relationshipDetach, relationshipReparent, dependencyAdd, dependencyRemove, relationshipGet:
		return dispatchRelationship(ctx, local, req)
	case decisionReleaseClaim:
		return track(ctx, req.Params, func(p claimReleaseParams) (ClaimReleaseReceipt, error) {
			return releaseClaim(local, p)
		})
	case externalReviewCreate, workflowStep, prObserve, decisionRecord, decisionGet, decisionList:
		return dispatchWorkflow(ctx, local, req, configs...)
	default:
		return dispatchComments(ctx, local, req)
	}
}

func track[P, R any](ctx context.Context, raw jsontext.Value, execute func(P) (R, error)) (any, errorCode) {
	var params P
	if !decodeParams(raw, &params) {
		return nil, codeInvalidRequest
	}
	if ctx.Err() != nil {
		return nil, codeInternal
	}
	result, err := execute(params)
	return resultOrError(result, err)
}

var paramDecoders = json.JoinUnmarshalers(json.UnmarshalFunc(decodeEvidenceProvenance),
	json.UnmarshalFunc(decodeTADDecisionRequest), workflowSubjectDecoders)

func decodeParams(raw jsontext.Value, params any) bool {
	return validParams(raw) && json.Unmarshal(raw, params, json.RejectUnknownMembers(true), json.WithUnmarshalers(paramDecoders)) == nil
}

func resultOrError(result any, err error) (any, errorCode) {
	switch {
	case err == nil:
		return result, ""
	case errors.Is(err, ErrInvalidRequest):
		return nil, codeInvalidRequest
	case errors.Is(err, ErrProbeRoute):
		return nil, codeProbeRoute
	case errors.Is(err, ErrProbeSource):
		return nil, codeProbeSource
	case errors.Is(err, tracking.ErrReservationCapacity):
		return nil, codeProbeCapacity
	case errors.Is(err, ErrPRBinding):
		return nil, codePRBinding
	case errors.Is(err, ErrPRProvider):
		return nil, codePRProvider
	case errors.Is(err, tracking.ErrInvalid):
		return nil, codeInvalidInput
	case errors.Is(err, tracking.ErrNotFound):
		return nil, codeNotFound
	case errors.Is(err, tracking.ErrInvestigationUnconfirmed):
		return nil, codeInvestigationUnconfirmed
	case errors.Is(err, tracking.ErrInvestigationMismatch):
		return nil, codeInvestigationMismatch
	case errors.Is(err, tracking.ErrClaimRunMismatch):
		return nil, codeClaimRunMismatch
	case errors.Is(err, tracking.ErrClaimInboxUnresolved):
		return nil, codeClaimInboxUnresolved
	case decisionRefusal(err) != "":
		return nil, decisionRefusal(err)
	case errors.Is(err, tracking.ErrConflict):
		return nil, codeConflict
	case errors.Is(err, tracking.ErrCycle):
		return nil, codeCycle
	case errors.Is(err, tracking.ErrTransition):
		return nil, codeTransition
	case errors.Is(err, store.ErrCorrupt):
		return nil, codeCorruptStore
	case errors.Is(err, tracking.ErrMetricsEvidenceLimit):
		return nil, codeMetricsLimit
	case errors.Is(err, tracking.ErrDailyCalendar):
		return nil, codeDailyCalendar
	case errors.Is(err, ErrInvalidTransfer):
		return nil, codeInvalidTransfer
	case errors.Is(err, ErrArtifactTooLarge):
		return nil, codeArtifactTooLarge
	case errors.Is(err, tracking.ErrArtifactContent), errors.Is(err, tracking.ErrUnsafeArtifact):
		return nil, codeArtifactContent
	default:
		return nil, codeInternal
	}
}

func validParams(raw jsontext.Value) bool {
	return validObject(raw, "")
}

func validObject(raw jsontext.Value, nullable string) bool {
	if raw.Kind() != '{' {
		return false
	}
	// The envelope decoder already validates JSON syntax. Check each
	// parameter before unmarshaling into Go fields, where null could turn
	// into a valid-looking zero value.
	decoder := jsontext.NewDecoder(bytes.NewReader(raw))
	_, _ = decoder.ReadToken()
	for decoder.PeekKind() == '"' {
		name, _ := decoder.ReadToken()
		isNullable := name.String() == nullable
		if decoder.PeekKind() == 'n' && !isNullable {
			return false
		}
		_, _ = decoder.ReadValue()
	}
	return true
}

// Wire decoding checks member presence before ordinary Go zero values can
// obscure omissions. The tracking types validate the decoded record data.
var recordResultDecoders = json.JoinUnmarshalers(
	json.UnmarshalFunc(decodeProjectResult),
	json.UnmarshalFunc(decodeTaskResult),
	json.UnmarshalFunc(decodeCommentResult),
	json.UnmarshalFunc(decodeArtifactResult),
	json.UnmarshalFunc(decodeEvidenceProvenance),
	json.UnmarshalFunc(decodeHumanDecision),
	json.UnmarshalFunc(decodeInboxEntryResult),
	json.UnmarshalFunc(decodeExecutionControlResult),
	json.UnmarshalFunc(decodeDecisionReceipt),
	json.UnmarshalFunc(decodeRelationshipChange),
	json.UnmarshalFunc(decodeRelationshipSnapshot),
	json.UnmarshalFunc(decodeSplitReceipt),
)

var trackingResultDecoders = json.WithUnmarshalers(json.JoinUnmarshalers(
	recordResultDecoders,
	json.UnmarshalFunc(decodePageResult[tracking.Project]),
	json.UnmarshalFunc(decodePageResult[tracking.Task]),
	json.UnmarshalFunc(decodePageResult[tracking.Comment]),
	json.UnmarshalFunc(decodePageResult[tracking.ArtifactVersion]),
	json.UnmarshalFunc(decodePageResult[tracking.HumanDecision]),
	json.UnmarshalFunc(decodePageResult[tracking.InboxEntry]),
	json.UnmarshalFunc(decodeTADResult[tracking.TADView]),
	json.UnmarshalFunc(decodeTADResult[tracking.TADPlan]),
	json.UnmarshalFunc(decodeTADResult[tracking.TADDecision]),
	json.UnmarshalFunc(decodeTADResult[tracking.Page[tracking.TADDecision]]),
))

func decodeProjectResult(data []byte, project *tracking.Project) error {
	type projectFields tracking.Project
	var reply struct {
		projectFields
		Description *string    `json:"description"`
		UpdatedAt   *time.Time `json:"updated_at"`
	}
	if err := json.Unmarshal(data, &reply, json.RejectUnknownMembers(true)); err != nil {
		return err
	}
	if reply.Description == nil || reply.UpdatedAt == nil {
		return ErrProtocol
	}
	*project = tracking.Project(reply.projectFields)
	project.Description = *reply.Description
	project.UpdatedAt = *reply.UpdatedAt
	return nil
}

func decodeTaskResult(data []byte, task *tracking.Task) error {
	type taskFields tracking.Task
	var reply struct {
		taskFields
		Description    *string        `json:"description"`
		OriginalReport *string        `json:"original_report"`
		Labels         jsontext.Value `json:"labels"`
		UpdatedAt      *time.Time     `json:"updated_at"`
	}
	if !validObject(jsontext.Value(data), "labels") ||
		json.Unmarshal(data, &reply, json.RejectUnknownMembers(true), json.WithUnmarshalers(workflowSubjectDecoders)) != nil {
		return ErrProtocol
	}
	if reply.Description == nil || reply.OriginalReport == nil || reply.Labels == nil || reply.UpdatedAt == nil ||
		json.Unmarshal(reply.Labels, &reply.taskFields.Labels) != nil {
		return ErrProtocol
	}
	*task = tracking.Task(reply.taskFields)
	task.Description = *reply.Description
	task.OriginalReport = *reply.OriginalReport
	task.UpdatedAt = *reply.UpdatedAt
	return nil
}

func decodePageResult[T any](data []byte, page *tracking.Page[T]) error {
	var reply struct {
		Items      []T     `json:"items"`
		NextCursor *string `json:"next_cursor"`
	}
	if err := json.Unmarshal(data, &reply, json.RejectUnknownMembers(true), json.WithUnmarshalers(recordResultDecoders)); err != nil {
		return err
	}
	if reply.Items == nil || reply.NextCursor == nil {
		return ErrProtocol
	}
	*page = tracking.Page[T]{Items: reply.Items, NextCursor: *reply.NextCursor}
	return nil
}

func validPageResult[T any, ID ~string](limit int, cursor string, validItem func(T) bool, itemID func(T) ID) func(tracking.Page[T]) bool {
	return func(page tracking.Page[T]) bool {
		if len(page.Items) > limit {
			return false
		}
		if page.NextCursor != "" && (len(page.Items) != limit || page.NextCursor == cursor) {
			return false
		}
		var previous ID
		for _, item := range page.Items {
			id := itemID(item)
			if !validItem(item) || id <= previous {
				return false
			}
			previous = id
		}
		return true
	}
}
