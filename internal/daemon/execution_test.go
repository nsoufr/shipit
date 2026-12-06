package daemon

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/contribyard/shipit/internal/store"
	"github.com/contribyard/shipit/internal/tracking"
)

const executionGetMethod = "project.execution.get"
const executionEnableMethod = "project.execution.enable"
const executionPauseMethod = "project.execution.pause"

func TestProjectExecutionWireRejectsMalformedRequests(t *testing.T) {
	cfg := layout(t)
	cancel, done := start(t, cfg)
	defer func() { cancel(); stopped(t, done) }()
	client := Client{RuntimeDir: cfg.RuntimeDir}
	_, err := client.CreateProject(t.Context(), projectOne, tracking.ProjectDraft{Name: "Execution fixture"})
	check(t, err)
	scope := fmt.Sprintf(`"project_id":%q`, projectOne)
	enabled := scope + `,"revision":0,"actor":"One"`
	for _, tc := range []struct{ name, method, fields, code string }{
		{"missing scope", executionGetMethod, "", "invalid_request"},
		{"missing revision", executionEnableMethod, scope + `,"actor":"One"`, "invalid_request"},
		{"missing actor", executionPauseMethod, scope + `,"revision":0`, "invalid_request"},
		{"null scope", executionGetMethod, `"project_id":null`, "invalid_request"},
		{"numeric scope", executionEnableMethod, `"project_id":5,"revision":0,"actor":"One"`, "invalid_request"},
		{"null revision", executionEnableMethod, scope + `,"revision":null,"actor":"One"`, "invalid_request"},
		{"null actor", executionPauseMethod, scope + `,"revision":0,"actor":null`, "invalid_request"},
		{"unknown member", executionGetMethod, scope + `,"actor":"One"`, "invalid_request"},
		{"unrequested state", executionEnableMethod, enabled + `,"state":"enabled"`, "invalid_request"},
		{"duplicate scope", executionGetMethod, scope + "," + scope, "invalid_request"},
		{"duplicate revision", executionEnableMethod, enabled + `,"revi\u0073ion":0`, "invalid_request"},
		{"case variant", executionPauseMethod, strings.Replace(enabled, "actor", "Actor", 1), "invalid_request"},
		{"revision string", executionEnableMethod, strings.Replace(enabled, `0,`, `"0",`, 1), "invalid_request"},
		{"negative revision", executionEnableMethod, strings.Replace(enabled, `0,`, `-1,`, 1), "invalid_request"},
		{"noninteger revision", executionEnableMethod, strings.Replace(enabled, `0,`, `0.1,`, 1), "invalid_request"},
		{"actor object", executionPauseMethod, strings.Replace(enabled, `"One"`, `{}`, 1), "invalid_request"},
		{"invalid UTF-8 actor", executionPauseMethod, strings.Replace(enabled, "One", "\xff", 1), "invalid_request"},
		{"invalid Unicode actor", executionEnableMethod, strings.Replace(enabled, "One", `\ud800`, 1), "invalid_request"},
		{"large confirmed frame", executionEnableMethod, strings.Replace(enabled, "One", strings.Repeat("x", maxTrackingRequest), 1), "request_too_large"},
		{"actor too long", executionEnableMethod, strings.Replace(enabled, "One", strings.Repeat("x", 257), 1), "invalid_input"},
		{"empty actor", executionPauseMethod, strings.Replace(enabled, "One", " ", 1), "invalid_input"},
		{"invalid scope", executionGetMethod, `"project_id":"foreign"`, "invalid_input"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wire := fmt.Sprintf("{\"version\":1,\"method\":%q,\"params\":{%s}}\n", tc.method, tc.fields)
			want := fmt.Sprintf("{\"version\":1,\"error\":%q}\n", tc.code)
			if reply := rawTracking(t, cfg, wire); string(reply) != want {
				t.Fatalf("reply = %.300s, want %s", reply, want)
			}
		})
	}
	for _, invalid := range []string{"", `,"params":null`, `,"params":[{}]`} {
		wire := fmt.Sprintf("{\"version\":1,\"method\":%q%s}\n", executionEnableMethod, invalid)
		if reply := rawTracking(t, cfg, wire); string(reply) != "{\"version\":1,\"error\":\"invalid_request\"}\n" {
			t.Fatalf("invalid parameters = %q", reply)
		}
	}
	control, err := client.GetProjectExecution(t.Context(), projectOne)
	check(t, err)
	if control != (tracking.ExecutionControl{ProjectID: projectOne, State: tracking.ExecutionPaused}) {
		t.Fatalf("failed requests changed state: %+v", control)
	}
}

func TestProjectExecutionTypedClientValidatesRequestOutcomes(t *testing.T) {
	defaultReply := fmt.Sprintf(`{"project_id":%q,"state":"paused","revision":0}`, projectOne)
	enabledReply := fmt.Sprintf(`{"project_id":%q,"state":"enabled","revision":1,"actor":"One","updated_at":%q}`, projectOne, inboxTestTime)
	pausedReply := fmt.Sprintf(`{"project_id":%q,"state":"paused","revision":2,"actor":"One","updated_at":%q}`, projectOne, inboxTestTime)
	for _, tc := range []struct {
		name, operation, payload string
		revision                 uint64
		wantErr                  bool
	}{
		{"get implicit", executionGetMethod, defaultReply, 0, false},
		{"get effective", executionGetMethod, enabledReply, 0, false},
		{"pause implicit", executionPauseMethod, defaultReply, 0, false},
		{"enable effective", executionEnableMethod, enabledReply, 0, false},
		{"pause effective", executionPauseMethod, pausedReply, 1, false},
		{"enabled replay preserves other actor", executionEnableMethod, strings.Replace(enabledReply, "One", "Other", 1), 1, false},
		{"paused replay preserves other actor", executionPauseMethod, strings.Replace(pausedReply, "One", "Other", 1), 2, false},
		{"get wrong scope", executionGetMethod, strings.Replace(defaultReply, string(projectOne), string(projectTwo), 1), 0, true},
		{"get missing revision", executionGetMethod, strings.Replace(defaultReply, `,"revision":0`, "", 1), 0, true},
		{"get missing state", executionGetMethod, strings.Replace(defaultReply, `,"state":"paused"`, "", 1), 0, true},
		{"get null revision", executionGetMethod, strings.Replace(defaultReply, `"revision":0`, `"revision":null`, 1), 0, true},
		{"get duplicate revision", executionGetMethod, strings.Replace(defaultReply, `"revision":0`, `"revision":0,"revi\u0073ion":0`, 1), 0, true},
		{"get wrong state", executionGetMethod, strings.Replace(defaultReply, "paused", "enabled", 1), 0, true},
		{"get implicit actor", executionGetMethod, strings.TrimSuffix(defaultReply, "}") + `,"actor":""}`, 0, true},
		{"get implicit null actor", executionGetMethod, strings.TrimSuffix(defaultReply, "}") + `,"actor":null}`, 0, true},
		{"get implicit null time", executionGetMethod, strings.TrimSuffix(defaultReply, "}") + `,"updated_at":null}`, 0, true},
		{"get null state", executionGetMethod, strings.Replace(defaultReply, `"paused"`, "null", 1), 0, true},
		{"get actor type", executionGetMethod, strings.Replace(enabledReply, `"One"`, "1", 1), 0, true},
		{"get absent actor", executionGetMethod, strings.Replace(pausedReply, `"actor":"One",`, "", 1), 0, true},
		{"get absent time", executionGetMethod, strings.Replace(enabledReply, fmt.Sprintf(`,"updated_at":%q`, inboxTestTime), "", 1), 0, true},
		{"get lossy time", executionGetMethod, strings.Replace(enabledReply, "789Z", "7891Z", 1), 0, true},
		{"get incompatible time offset", executionGetMethod, strings.Replace(enabledReply, "789Z", "789+00:00", 1), 0, true},
		{"get impossible effective state", executionGetMethod, strings.Replace(enabledReply, "enabled", "paused", 1), 0, true},
		{"get unknown member", executionGetMethod, strings.TrimSuffix(enabledReply, "}") + `,"claim":true}`, 0, true},
		{"enable wrong outcome", executionEnableMethod, defaultReply, 0, true},
		{"pause wrong outcome", executionPauseMethod, enabledReply, 1, true},
		{"enable wrong scope", executionEnableMethod, strings.Replace(enabledReply, string(projectOne), string(projectTwo), 1), 0, true},
		{"enable wrong actor", executionEnableMethod, strings.Replace(enabledReply, "One", "Other", 1), 0, true},
		{"pause skips revision", executionPauseMethod, strings.Replace(pausedReply, `"revision":2`, `"revision":4`, 1), 1, true},
		{"enable older revision", executionEnableMethod, enabledReply, 3, true},
		{"pause cannot wrap revision", executionPauseMethod, defaultReply, ^uint64(0), true},
		{"pause cannot invent revision zero mutation", executionPauseMethod, pausedReply, 0, true},
		{"mutation receives null", executionEnableMethod, "null", 0, true},
		{"mutation receives no result", executionEnableMethod, "", 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mutates := tc.operation != executionGetMethod
			var frame []byte
			if tc.payload != "" {
				frame = []byte(`{"version":1,"result":` + tc.payload + "}\n")
			}
			c, once := trackingReplyPeer(t, tc.operation, frame)
			var control tracking.ExecutionControl
			var err error
			switch tc.operation {
			case executionEnableMethod:
				control, err = c.EnableProjectExecution(t.Context(), projectOne, tc.revision, "One")
			case executionPauseMethod:
				control, err = c.PauseProjectExecution(t.Context(), projectOne, tc.revision, "One")
			default:
				control, err = c.GetProjectExecution(t.Context(), projectOne)
			}
			if tc.wantErr {
				if (tc.payload != "" && !errors.Is(err, ErrProtocol)) || errors.Is(err, ErrUncertainWrite) != mutates || control != (tracking.ExecutionControl{}) {
					t.Fatalf("malformed response returned %+v, %v", control, err)
				}
				once()
				return
			}
			check(t, err)
			once()
			if control.ProjectID != projectOne || control.State == "" || (control.Revision > 0 && (control.Actor == "" || control.UpdatedAt.IsZero())) {
				t.Fatalf("incomplete execution control: %+v", control)
			}
		})
	}
}

func TestProjectExecutionTypedErrors(t *testing.T) {
	for _, tc := range []struct {
		method, code string
		want         error
		uncertain    bool
	}{
		{executionEnableMethod, "conflict", tracking.ErrConflict, false},
		{executionPauseMethod, "not_found", tracking.ErrNotFound, false},
		{executionEnableMethod, "corrupt_store", store.ErrCorrupt, false},
		{executionPauseMethod, "internal_error", ErrServer, true},
		{executionEnableMethod, "response_too_large", ErrResponseTooLarge, true},
		{executionEnableMethod, "transition", ErrProtocol, true},
		{executionGetMethod, "conflict", ErrProtocol, false},
		{executionGetMethod, "corrupt_store", store.ErrCorrupt, false},
	} {
		t.Run(tc.method+"/"+tc.code, func(t *testing.T) {
			frame := []byte(fmt.Sprintf("{\"version\":1,\"error\":%q}\n", tc.code))
			c, once := trackingReplyPeer(t, tc.method, frame)
			var err error
			switch tc.method {
			case executionEnableMethod:
				_, err = c.EnableProjectExecution(t.Context(), projectOne, 0, "actor")
			case executionPauseMethod:
				_, err = c.PauseProjectExecution(t.Context(), projectOne, 0, "actor")
			default:
				_, err = c.GetProjectExecution(t.Context(), projectOne)
			}
			wantError(t, err, tc.want)
			once()
			if errors.Is(err, ErrUncertainWrite) != tc.uncertain {
				t.Fatalf("uncertainty classification = %v", err)
			}
		})
	}
	c := Client{}
	_, err := c.GetProjectExecution(t.Context(), "invalid")
	wantError(t, err, tracking.ErrInvalid)
	_, err = c.EnableProjectExecution(t.Context(), "invalid", 0, "actor")
	wantError(t, err, tracking.ErrInvalid)
	_, err = c.PauseProjectExecution(t.Context(), projectOne, 0, "")
	wantError(t, err, tracking.ErrInvalid)
}

func TestProjectExecutionCanceledDispatchDoesNotTouchStorage(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	params := jsontext.Value(fmt.Sprintf(`{"project_id":%q,"revision":0,"actor":"One"}`, projectOne))
	result, code := dispatchTracking(ctx, nil, request{Method: executionEnableMethod, Params: params})
	if result != nil || code != codeInternal {
		t.Fatalf("canceled dispatch returned %+v, %q", result, code)
	}
}
