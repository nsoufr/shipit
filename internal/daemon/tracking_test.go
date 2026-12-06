package daemon

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
	"github.com/contribyard/shipit/internal/tracking"
)

var (
	projectOne = project.ID(strings.Repeat("a", 64))
	projectTwo = project.ID(strings.Repeat("b", 64))
)

func rawTracking(t *testing.T, cfg Config, message string) []byte {
	t.Helper()
	addr := &net.UnixAddr{Name: filepath.Join(cfg.RuntimeDir, socketName), Net: "unix"}
	conn, err := net.DialUnix("unix", nil, addr)
	check(t, err)
	defer conn.Close()
	check(t, conn.SetDeadline(time.Now().Add(3*time.Second)))
	_, err = io.WriteString(conn, message)
	check(t, err)
	check(t, conn.CloseWrite())
	reply, err := bufio.NewReader(conn).ReadBytes('\n')
	check(t, err)
	return reply
}

func TestTrackingWireCreatesAndReads(t *testing.T) {
	cfg := layout(t)
	cancel, result := start(t, cfg)
	defer func() { cancel(); stopped(t, result) }()

	type reply struct {
		Version int              `json:"version"`
		Result  tracking.Project `json:"result"`
		Error   string           `json:"error"`
	}
	create := rawTracking(t, cfg, `{"version":1,"method":"project.create","params":{"project_id":"`+string(projectOne)+`","name":"Shipit"}}`+"\n")
	var created reply
	check(t, json.Unmarshal(create, &created))
	if created.Version != 1 || created.Error != "" || created.Result.ID != projectOne ||
		created.Result.Name != "Shipit" || created.Result.Revision != 1 || created.Result.CreatedAt.IsZero() {
		t.Fatalf("project create = %s", create)
	}
	read := rawTracking(t, cfg, `{"version":1,"method":"project.get","params":{"project_id":"`+string(projectOne)+`"}}`+"\n")
	var fetched reply
	check(t, json.Unmarshal(read, &fetched))
	if fetched != created {
		t.Fatalf("project get = %s, created = %s", read, create)
	}
}

func TestMalformedTrackingRequestsDoNotMutate(t *testing.T) {
	cfg := layout(t)
	cancel, result := start(t, cfg)
	defer func() { cancel(); stopped(t, result) }()
	prefix := `{"version":1,"method":"project.create","params":`
	base := `{"project_id":"` + string(projectOne) + `","name":"Shipit"`
	for _, tc := range []struct{ name, request, code string }{
		{"missing payload", `{"version":1,"method":"project.create"}` + "\n", "invalid_request"},
		{"null payload", prefix + "null}\n", "invalid_request"},
		{"array payload", prefix + "[]}\n", "invalid_request"},
		{"null field", prefix + base + `,"description":null}}` + "\n", "invalid_request"},
		{"duplicate member", prefix + base + `,"name":"second"}}` + "\n", "invalid_request"},
		{"unknown field", prefix + base + `,"extra":0}}` + "\n", "invalid_request"},
		{"case sensitive", prefix + base + `,"Description":"wrong"}}` + "\n", "invalid_request"},
		{"wrong type", prefix + base + `,"description":42}}` + "\n", "invalid_request"},
		{"unpaired surrogate", prefix + base + `,"description":"\uD800"}}` + "\n", "invalid_request"},
		{"invalid UTF-8", prefix + base + `,"description":"` + "\xff" + `"}}` + "\n", "invalid_request"},
		{"oversized", prefix + base + `,"description":"` + strings.Repeat("x", maxTrackingRequest) + `"}}` + "\n", "request_too_large"},
		{"incomplete frame", prefix + base + "}}", "invalid_request"},
		{"invalid ID", prefix + `{"project_id":"bad","name":"Shipit"}}` + "\n", "invalid_input"},
		{"invalid project page size", `{"version":1,"method":"project.list","params":{"limit":101}}` + "\n", "invalid_input"},
		{"invalid task page owner", `{"version":1,"method":"task.list","params":{"project_id":"bad"}}` + "\n", "invalid_input"},
		{"health with params", `{"version":1,"method":"health","params":{}}` + "\n", "invalid_request"},
		{"unsupported health with params", `{"version":2,"method":"health","params":{}}` + "\n", "invalid_request"},
		{"long bad key", `{"\q"` + strings.Repeat(" ", maxFrame) + "\n", "invalid_request"},
		{"long missing method value", `{"method":` + strings.Repeat(" ", maxFrame) + "\n", "invalid_request"},
		{"long malformed header value", `{"version":[` + strings.Repeat(" ", maxFrame) + "\n", "invalid_request"},
		{"long missing method", `{"version":1,` + strings.Repeat(" ", maxFrame) + "\n", "invalid_request"},
		{"unsupported", `{"version":2,"method":"project.create","params":{}` + "}\n", "unsupported_version"},
		{"unavailable operation", `{"version":1,"method":"project.delete","params":{}` + "}\n", "unknown_method"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reply := rawTracking(t, cfg, tc.request)
			want := `{"version":1,"error":"` + tc.code + `"}` + "\n"
			if string(reply) != want {
				t.Fatalf("reply = %s, want %s", reply, want)
			}
		})
	}
	read := rawTracking(t, cfg, `{"version":1,"method":"project.get","params":{"project_id":"`+string(projectOne)+`"}}`+"\n")
	if string(read) != `{"version":1,"error":"not_found"}`+"\n" {
		t.Fatalf("malformed requests changed records: %s", read)
	}
}

func TestTrackingFrameLimits(t *testing.T) {
	cfg := layout(t)
	cancel, result := start(t, cfg)
	defer func() { cancel(); stopped(t, result) }()
	health := `{"version":1,"method":"health"}`
	exact := health + strings.Repeat(" ", maxFrame-len(health)-1)
	if reply := rawTracking(t, cfg, exact+"\n"); string(reply) != `{"version":1,"status":"ready"}`+"\n" {
		t.Fatalf("health at its limit = %s", reply)
	}
	if reply := rawTracking(t, cfg, exact+" \n"); string(reply) != `{"version":1,"error":"invalid_request"}`+"\n" {
		t.Fatalf("oversized health = %s", reply)
	}

	client := Client{RuntimeDir: cfg.RuntimeDir}
	ctx := t.Context()
	example := `{"version":1,"method":"project.create","params":{"project_id":"` + string(projectOne) + `","name":"Boundary","description":""}}` + "\n"
	draft := tracking.ProjectDraft{Name: "Boundary", Description: strings.Repeat("x", maxTrackingRequest-len(example))}
	created, err := client.CreateProject(ctx, projectOne, draft)
	check(t, err)
	if created.Description != draft.Description {
		t.Fatal("boundary request did not preserve the full description")
	}
	draft.Description += "x"
	_, err = client.CreateProject(ctx, projectTwo, draft)
	wantError(t, err, ErrRequestTooLarge)
	_, err = client.GetProject(ctx, projectTwo)
	wantError(t, err, tracking.ErrNotFound)

	// Each stored report appears twice in results while it is also the
	// current description. Full pages may therefore exceed the wire limit.
	report := strings.Repeat("é", 400_000)
	for range 3 {
		task, err := client.CreateTask(ctx, projectOne, tracking.NewTask{Title: "Long report", OriginalReport: report})
		check(t, err)
		if task.Description != report || task.OriginalReport != report {
			t.Fatal("large report was truncated")
		}
	}
	_, err = client.ListTasks(ctx, projectOne, tracking.PageRequest{})
	wantError(t, err, ErrResponseTooLarge)
	var cursor string
	for range 3 {
		page, err := client.ListTasks(ctx, projectOne, tracking.PageRequest{Cursor: cursor, Limit: 1})
		check(t, err)
		if len(page.Items) != 1 || page.Items[0].OriginalReport != report {
			t.Fatal("paging did not recover a complete report after the oversized response")
		}
		cursor = page.NextCursor
	}
	if cursor != "" {
		t.Fatal("unexpected continuation after the final large report")
	}
}

func TestTrackingTypedRejectionsLeaveNoAuditEvents(t *testing.T) {
	cfg := layout(t)
	cancel, done := start(t, cfg)
	client := Client{RuntimeDir: cfg.RuntimeDir}
	ctx := t.Context()
	canceled, cancelClient := context.WithCancel(ctx)
	cancelClient()
	_, err := client.CreateProject(canceled, projectTwo, tracking.ProjectDraft{Name: "Canceled"})
	wantError(t, err, context.Canceled)
	if errors.Is(err, ErrUncertainWrite) {
		t.Fatal("pre-canceled create may have dispatched")
	}
	created, err := client.CreateProject(ctx, projectOne, tracking.ProjectDraft{Name: "Track"})
	check(t, err)
	_, err = client.CreateProject(ctx, projectOne, tracking.ProjectDraft{Name: "Duplicate"})
	wantError(t, err, tracking.ErrConflict)
	_, err = client.CreateTask(ctx, projectTwo, tracking.NewTask{Title: "Missing project"})
	wantError(t, err, tracking.ErrNotFound)
	_, err = client.CreateTask(ctx, projectOne, tracking.NewTask{Title: "Duplicate labels", Labels: []string{"a", "a"}})
	wantError(t, err, tracking.ErrInvalid)
	_, err = client.CreateTask(ctx, projectOne, tracking.NewTask{Title: "Priority out of range", Priority: 5})
	wantError(t, err, tracking.ErrInvalid)
	_, err = client.UpdateProject(ctx, projectOne, created.Revision, tracking.ProjectDraft{Name: "Invalid UTF-8", Description: "\xff"})
	wantError(t, err, tracking.ErrInvalid)
	updated, err := client.UpdateProject(ctx, projectOne, created.Revision, tracking.ProjectDraft{Name: "Track renamed"})
	check(t, err)
	if updated.Revision != 2 || updated.Name != "Track renamed" {
		t.Fatalf("valid project update = %+v", updated)
	}
	_, err = client.ListProjects(ctx, tracking.PageRequest{Limit: 101})
	wantError(t, err, tracking.ErrInvalid)
	page, err := client.ListTasks(ctx, projectOne, tracking.PageRequest{})
	check(t, err)
	if page.Items == nil || len(page.Items) != 0 || page.NextCursor != "" {
		t.Fatalf("rejected mutations changed task page: %+v", page)
	}
	cancel()
	stopped(t, done)
	db, err := store.Open(filepath.Join(cfg.DataDir, dbName))
	check(t, err)
	defer db.Close()
	events, err := db.Events(0, 20)
	check(t, err)
	if len(events) != 2 {
		t.Fatalf("expected two events from accepted mutations, got %d", len(events))
	}
}

func TestTrackingCorruptAndLegacyOversizedRecords(t *testing.T) {
	cfg := layout(t)
	check(t, os.Mkdir(cfg.DataDir, 0700))
	db, err := store.Open(filepath.Join(cfg.DataDir, dbName))
	check(t, err)
	local := tracking.NewLocal(db, func() time.Time { return time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC) })
	_, err = local.CreateProject(projectOne, tracking.ProjectDraft{Name: "Legacy project"})
	check(t, err)
	large, err := local.CreateTask(projectOne, tracking.NewTask{Title: "Legacy report", OriginalReport: strings.Repeat("x", maxTrackingResponse)})
	check(t, err)
	edited, err := local.CreateTask(projectOne, tracking.NewTask{Title: "Cleared description", OriginalReport: "kept"})
	check(t, err)
	edited, err = local.UpdateTask(projectOne, edited.ID, edited.Revision, tracking.TaskDraft{Title: edited.Title})
	check(t, err)
	badID := tracking.TaskID(strings.Repeat("0", 32))
	legacyID := tracking.TaskID(strings.Repeat("1", 32))
	namespace := "tracking.tasks." + string(projectOne)
	legacy := `{"id":"` + string(legacyID) + `","project_id":"` + string(projectOne) +
		`","title":"Legacy defaults","original_report":"kept","priority":4,"revision":2,` +
		`"created_at":"2026-01-02T03:04:05Z","updated_at":"2026-01-02T03:04:05Z"}`
	check(t, db.Write([]store.Change{
		{Namespace: namespace, Key: string(badID), Value: []byte("{}")},
		{Namespace: namespace, Key: string(legacyID), Value: []byte(legacy)},
	}, []store.NewEvent{{Namespace: "fixture", Data: []byte("stored task fixtures")}}))
	check(t, db.Close())

	cancel, done := start(t, cfg)
	client := Client{RuntimeDir: cfg.RuntimeDir}
	ctx := t.Context()
	editedResult, err := client.GetTask(ctx, projectOne, edited.ID)
	check(t, err)
	if editedResult.Revision != 2 || editedResult.Description != "" || editedResult.OriginalReport != "kept" ||
		!editedResult.UpdatedAt.Equal(editedResult.CreatedAt) {
		t.Fatalf("real edit did not preserve report and clock: %+v", editedResult)
	}
	legacyResult, err := client.GetTask(ctx, projectOne, legacyID)
	check(t, err)
	if legacyResult.Description != "" || legacyResult.Labels != nil || legacyResult.OriginalReport != "kept" ||
		legacyResult.Phase != tracking.PhaseBacklog || legacyResult.Status != tracking.StatusQueued {
		t.Fatalf("legacy result used incorrect defaults: %+v", legacyResult)
	}
	_, err = client.GetTask(ctx, projectOne, badID)
	wantError(t, err, store.ErrCorrupt)
	_, err = client.GetTask(ctx, projectOne, large.ID)
	wantError(t, err, ErrResponseTooLarge)
	_, err = client.UpdateTask(ctx, projectOne, large.ID, large.Revision, tracking.TaskDraft{Title: "Legacy report edited"})
	wantError(t, err, ErrResponseTooLarge)
	wantError(t, err, ErrUncertainWrite)
	cancel()
	stopped(t, done)

	db, err = store.Open(filepath.Join(cfg.DataDir, dbName))
	check(t, err)
	defer db.Close()
	persisted, err := tracking.NewLocal(db, nil).GetTask(projectOne, large.ID)
	check(t, err)
	if persisted.Revision != 2 || persisted.OriginalReport != large.OriginalReport || persisted.Title != "Legacy report edited" || persisted.Description != "" {
		t.Fatal("oversized result altered persisted legacy data")
	}
}

func TestTrackingServerObservedCancellationDoesNotDispatch(t *testing.T) {
	cfg := layout(t)
	check(t, os.Mkdir(cfg.DataDir, 0700))
	db, err := store.Open(filepath.Join(cfg.DataDir, dbName))
	check(t, err)
	defer db.Close()
	local := tracking.NewLocal(db, nil)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	req := request{Version: 1, Method: projectCreate, Params: []byte(`{"project_id":"` + string(projectOne) + `","name":"Canceled"}`)}
	value, code := dispatchTracking(ctx, local, req)
	if value != nil || code != codeInternal {
		t.Fatalf("unexpected canceled dispatch: %v, %s", value, code)
	}
	_, err = local.GetProject(projectOne)
	wantError(t, err, tracking.ErrNotFound)
	events, err := db.Events(0, 10)
	check(t, err)
	if len(events) != 0 {
		t.Fatal("canceled dispatch unexpectedly wrote events")
	}

	check(t, db.Close())
	value, code = dispatchTracking(t.Context(), local, req)
	if value != nil || code != codeInternal {
		t.Fatalf("unexpected closed store result: %v, %s", value, code)
	}
}

func TestTrackingClientClassifiesPeerReplies(t *testing.T) {
	for _, tt := range []struct {
		name, body string
		want       error
		mutates    bool
		uncertain  bool
	}{
		{"lost read response", "", ErrUnavailable, false, false},
		{"lost write response", "", ErrUnavailable, true, true},
		{"truncated", `{"version":1`, ErrProtocol, true, true},
		{"oversized", strings.Repeat(" ", maxTrackingResponse), ErrProtocol, true, true},
		{"malformed", "{\n", ErrProtocol, true, true},
		{"wrong version", `{"version":2,"error":"conflict"}` + "\n", ErrProtocol, true, true},
		{"unknown field", `{"version":1,"error":"conflict","status":"ready"}` + "\n", ErrProtocol, true, true},
		{"unknown error", `{"version":1,"error":"nonsense"}` + "\n", ErrProtocol, true, true},
		{"unknown method", `{"version":1,"error":"unknown_method"}` + "\n", ErrUnknownMethod, true, false},
		{"definitive rejection", `{"version":1,"error":"invalid_request"}` + "\n", ErrInvalidRequest, true, false},
		{"conflict response with result", `{"version":1,"error":"conflict","result":null}` + "\n", ErrProtocol, true, true},
		{"invalid error field", `{"version":1,"error":["conflict"]}` + "\n", ErrProtocol, true, true},
		{"internal write error", `{"version":1,"error":"internal_error"}` + "\n", ErrServer, true, true},
		{"internal read error", `{"version":1,"error":"internal_error"}` + "\n", ErrServer, false, false},
		{"missing result", `{"version":1}` + "\n", ErrProtocol, false, false},
		{"incomplete result", `{"version":1,"result":{}}` + "\n", ErrProtocol, true, true},
		{"wrong item type", `{"version":1,"result":{"revision":"one"}}` + "\n", ErrProtocol, true, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := layout(t)
			check(t, os.Mkdir(cfg.RuntimeDir, 0700))
			listener := fixtureListener(t, cfg, 0600)
			replied := make(chan error, 1)
			go func() {
				conn, err := listener.AcceptUnix()
				if err != nil {
					replied <- err
					return
				}
				defer conn.Close()
				_ = conn.SetDeadline(time.Now().Add(time.Second))
				_, err = bufio.NewReader(conn).ReadBytes('\n')
				if err == nil {
					_, err = io.WriteString(conn, tt.body)
				}
				replied <- err
			}()
			client := Client{RuntimeDir: cfg.RuntimeDir}
			var got tracking.Project
			var err error
			if tt.mutates {
				got, err = client.CreateProject(t.Context(), projectOne, tracking.ProjectDraft{Name: "Synthetic"})
			} else {
				got, err = client.GetProject(t.Context(), projectOne)
			}
			wantError(t, err, tt.want)
			if errors.Is(err, ErrUncertainWrite) != tt.uncertain || got != (tracking.Project{}) {
				t.Fatalf("result = %+v, error = %v, expected uncertain = %t", got, err, tt.uncertain)
			}
			check(t, <-replied)
		})
	}
}

func TestTrackingCancellationAfterSendIsUncertain(t *testing.T) {
	cfg := layout(t)
	check(t, os.Mkdir(cfg.RuntimeDir, 0700))
	listener := fixtureListener(t, cfg, 0600)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, err := (Client{RuntimeDir: cfg.RuntimeDir}).CreateProject(ctx, projectOne, tracking.ProjectDraft{Name: "Synthetic"})
		result <- err
	}()
	conn, err := listener.AcceptUnix()
	check(t, err)
	defer conn.Close()
	check(t, conn.SetDeadline(time.Now().Add(time.Second)))
	_, err = bufio.NewReader(conn).ReadBytes('\n')
	check(t, err)
	cancel()
	select {
	case err := <-result:
		wantError(t, err, context.Canceled)
		wantError(t, err, ErrUncertainWrite)
	case <-time.After(time.Second):
		t.Fatal("mutation ignored cancellation while awaiting reply")
	}
}

type writeFault struct {
	io.Reader
	full bool
}

func (w writeFault) Write(p []byte) (int, error) {
	if w.full {
		return len(p), io.ErrClosedPipe
	}
	return len(p) - 1, io.ErrClosedPipe
}

func TestTrackingWriteFailureClassifiesCompleteFrame(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	var wire bytes.Buffer
	_, err := exchangeTracking(ctx, &wire, []byte("{}\n"), projectCreate, tracking.Project.Valid, true)
	wantError(t, err, context.Canceled)
	if wire.Len() != 0 || errors.Is(err, ErrUncertainWrite) {
		t.Fatal("cancellation observed before sending dispatched a mutation")
	}
	for _, full := range []bool{false, true} {
		_, err := exchangeTracking(t.Context(), writeFault{full: full}, []byte("{}\n"), projectCreate, tracking.Project.Valid, true)
		wantError(t, err, ErrUnavailable)
		if errors.Is(err, ErrUncertainWrite) != full {
			t.Fatalf("full frame = %t, write error = %v", full, err)
		}
	}
}

func TestTrackingClientDoesNotDispatchToAnUnavailableSocket(t *testing.T) {
	cfg := layout(t)
	client := Client{RuntimeDir: cfg.RuntimeDir}
	_, err := client.CreateProject(t.Context(), projectOne, tracking.ProjectDraft{Name: "No daemon"})
	wantError(t, err, ErrUnavailable)
	if errors.Is(err, ErrUncertainWrite) {
		t.Fatal("missing socket produced uncertain write")
	}
	check(t, os.Mkdir(cfg.RuntimeDir, 0700))
	listener := fixtureListener(t, cfg, 0600)
	listener.SetUnlinkOnClose(false)
	check(t, listener.Close())
	_, err = client.CreateProject(t.Context(), projectOne, tracking.ProjectDraft{Name: "Unreachable"})
	wantError(t, err, ErrUnavailable)
	if errors.Is(err, ErrUncertainWrite) {
		t.Fatal("dial failure produced uncertain write")
	}
}

func TestTrackingUnencodableReplyUsesInternalError(t *testing.T) {
	var buffer bytes.Buffer
	writeTrackingReply(&buffer, response{Version: protocolVersion, Result: make(chan int)}, maxTrackingResponse)
	if buffer.String() != `{"version":1,"error":"internal_error"}`+"\n" {
		t.Fatalf("reply = %s", buffer.String())
	}
}

func TestTrackingTaskReplyRequiresOriginalReport(t *testing.T) {
	base := `{"id":"` + strings.Repeat("a", 32) + `","project_id":"` + string(projectOne) +
		`","title":"Synthetic","description":"","priority":4,"labels":null,"phase":"backlog","status":"queued","revision":1,` +
		`"created_at":"2026-01-02T03:04:05Z","updated_at":"2026-01-02T03:04:05Z"`
	for _, suffix := range []string{"", `,"original_report":null`, `,"original_report":42`} {
		wire := &replyWire{response: strings.NewReader(`{"version":1,"result":` + base + suffix + "}}\n")}
		_, err := exchangeTracking(t.Context(), wire, []byte("{}\n"), taskUpdate, tracking.Task.Valid, true)
		wantError(t, err, ErrProtocol)
		wantError(t, err, ErrUncertainWrite)
	}
}

// A fully received bad response remains a protocol error if cancellation
// occurs during the read that completed the frame.
func TestTrackingReplyClassificationSurvivesCancellation(t *testing.T) {
	for _, tc := range []struct {
		name, frame string
		want        error
	}{
		{"invalid result", `{"version":1,"result":{}}` + "\n", ErrProtocol},
		{"wrong version", `{"version":2,"result":{}}` + "\n", ErrProtocol},
		{"unknown field", `{"version":1,"result":{},"other":true}` + "\n", ErrProtocol},
		{"both result and error", `{"version":1,"result":{},"error":"conflict"}` + "\n", ErrProtocol},
		{"definite conflict", `{"version":1,"error":"conflict"}` + "\n", tracking.ErrConflict},
		{"incomplete frame", `{"version":1,"result":{}`, context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, mutates := range []bool{false, true} {
				ctx, cancel := context.WithCancel(t.Context())
				wire := &replyWire{response: cancelOnRead{Reader: strings.NewReader(tc.frame), cancel: cancel}}
				got, err := exchangeTracking(ctx, wire, []byte("{}\n"), projectCreate, tracking.Project.Valid, mutates)
				cancel()
				uncertain := mutates && tc.want != tracking.ErrConflict
				if got != (tracking.Project{}) || !errors.Is(err, tc.want) || errors.Is(err, ErrUncertainWrite) != uncertain {
					t.Fatalf("mutation=%t returned %+v, %v, want zero, %v and uncertain=%t", mutates, got, err, tc.want, uncertain)
				}
			}
		})
	}
}

type cancelOnRead struct {
	io.Reader
	cancel context.CancelFunc
}

func (r cancelOnRead) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	r.cancel()
	return n, err
}

type replyWire struct {
	response io.Reader
}

func (wire *replyWire) Read(p []byte) (int, error) { return wire.response.Read(p) }

func (*replyWire) Write(p []byte) (int, error) { return len(p), nil }
