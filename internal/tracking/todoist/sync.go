package todoist

import (
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	maxCommands = 100
	maxForm     = 1 << 20
)

type Outcome string

const (
	Succeeded Outcome = "succeeded"
	Rejected  Outcome = "rejected"
	Uncertain Outcome = "uncertain"
)

// CommandResult is one provider receipt. Succeeded is acknowledgement of
// the command UUID, not verification of the resource's current state.
type CommandResult struct {
	UUID       OperationID
	TempID     TempID
	ResourceID ResourceID
	Outcome    Outcome
	ErrorCode  int
	HTTPStatus int
	RetryAfter time.Duration
	RetryAt    time.Time
}

type syncError struct {
	Code       int    `json:"error_code"`
	HTTPStatus int    `json:"http_code"`
	Message    string `json:"error"`
	Extra      struct {
		RetryAfter int32 `json:"retry_after"`
	} `json:"error_extra"`
}

func (e syncError) delay() time.Duration {
	return time.Duration(max(0, e.Extra.RetryAfter)) * time.Second
}

// Execute submits exactly one batch. Input errors return no receipts. After a
// submission, every command has an ordered receipt, even when the response
// cannot settle its outcome. Inspect receipts even when err is non-nil.
func (c *Client) Execute(ctx context.Context, commands ...Command) ([]CommandResult, error) {
	form, temporary, err := encodeBatch(commands)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	results := make([]CommandResult, len(commands))
	for i, command := range commands {
		results[i] = CommandResult{UUID: command.UUID(), TempID: command.TempID(), Outcome: Uncertain}
	}

	data, err := c.request(ctx, http.MethodPost, "sync", "", nil, form)
	if err != nil {
		var status *HTTPError
		if errors.As(err, &status) {
			for i := range results {
				results[i].HTTPStatus = status.Status
				results[i].RetryAfter = status.RetryAfter
				results[i].RetryAt = status.RetryAt
				if requestRejected(status.Status) {
					results[i].Outcome = Rejected
				}
			}
		}
		return results, err
	}
	return decodeReceipts(data, results, temporary)
}

func requestRejected(status int) bool {
	switch status {
	case http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound,
		http.StatusConflict, http.StatusRequestEntityTooLarge, http.StatusUnprocessableEntity, http.StatusTooManyRequests:
		return true
	default:
		return false
	}
}

func encodeBatch(commands []Command) (string, map[TempID]resourceKind, error) {
	if len(commands) == 0 || len(commands) > maxCommands {
		return "", nil, ErrInvalid
	}
	uuidSet := make(map[OperationID]bool)
	temporary := make(map[TempID]resourceKind)
	for _, command := range commands {
		if command.wire == "" || uuidSet[command.uuid] {
			return "", nil, ErrInvalid
		}
		uuidSet[command.uuid] = true
		if command.temp != "" {
			if temporary[command.temp] != "" {
				return "", nil, ErrInvalid
			}
			temporary[command.temp] = command.creates
		}
	}

	created := make(map[TempID]resourceKind)
	var batch strings.Builder
	batch.WriteByte('[')
	for i, command := range commands {
		for _, ref := range command.references {
			if ref.ref.temp != "" && created[ref.ref.temp] != ref.kind ||
				ref.ref.id != "" && temporary[TempID(ref.ref.id)] != "" {
				return "", nil, ErrInvalid
			}
		}
		if batch.Len()+len(command.wire)+2 > maxForm {
			return "", nil, ErrLimit
		}
		if i != 0 {
			batch.WriteByte(',')
		}
		batch.WriteString(command.wire)
		if command.temp != "" {
			created[command.temp] = command.creates
		}
	}
	batch.WriteByte(']')
	form := url.Values{"commands": {batch.String()}}.Encode()
	if len(form) > maxForm {
		return "", nil, ErrLimit
	}
	return form, temporary, nil
}

func decodeReceipts(data []byte, results []CommandResult, temporary map[TempID]resourceKind) ([]CommandResult, error) {
	var envelope struct {
		Status  map[OperationID]jsontext.Value `json:"sync_status"`
		Mapping map[TempID]jsontext.Value      `json:"temp_id_mapping"`
	}
	if json.Unmarshal(data, &envelope) != nil {
		return results, ErrProtocol
	}
	type createdIdentity struct {
		kind resourceKind
		id   ResourceID
	}
	bindings := make(map[createdIdentity]*CommandResult, len(temporary))
	var problem error
	for i := range results {
		result := &results[i]
		status := envelope.Status[result.UUID]
		delete(envelope.Status, result.UUID)
		mapping, hasMapping := envelope.Mapping[result.TempID]
		delete(envelope.Mapping, result.TempID)
		switch {
		case string(status) == `"ok"`:
			if result.TempID != "" {
				var id ResourceID
				if json.Unmarshal(mapping, &id) != nil || !id.valid() || temporary[TempID(id)] != "" {
					problem = ErrProtocol
					continue
				}
				identity := createdIdentity{kind: temporary[result.TempID], id: id}
				if previous := bindings[identity]; previous != nil {
					// Independent creates cannot both establish this binding.
					previous.Outcome, previous.ResourceID = Uncertain, ""
					problem = ErrProtocol
					continue
				}
				bindings[identity] = result
				result.ResourceID = id
			}
			result.Outcome = Succeeded
		default:
			var rejection syncError
			if json.Unmarshal(status, &rejection) != nil || rejection.Message == "" ||
				(rejection.Code <= 0 && (rejection.HTTPStatus < 400 || rejection.HTTPStatus >= 600)) || hasMapping {
				problem = ErrProtocol
				continue
			}
			result.Outcome = Rejected
			result.ErrorCode = rejection.Code
			result.HTTPStatus = rejection.HTTPStatus
			result.RetryAfter = rejection.delay()
		}
	}
	if len(envelope.Status) != 0 || len(envelope.Mapping) != 0 {
		problem = ErrProtocol
	}
	return results, problem
}
