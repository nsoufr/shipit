package todoist

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/tracking"
)

const fixtureToken = "synthetic-token-never-log"

func fixture(t *testing.T, h http.HandlerFunc) *Client {
	t.Helper()
	server := httptest.NewServer(h)
	t.Cleanup(server.Close)
	client, err := NewClient(fixtureToken, server.URL)
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func TestTaskPagesPreserveScopeAndLiteralData(t *testing.T) {
	const project = "000000000000009007199254740993"
	const cursor = "a+b=/🚀&?#%"
	c := fixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/v1/tasks" ||
			r.Header.Get("Authorization") != "Bearer "+fixtureToken ||
			r.URL.Query().Get("project_id") != project || r.URL.Query().Get("limit") != "50" {
			t.Errorf("invalid provider request: %s %s", r.Method, r.URL)
		}
		switch r.URL.Query().Get("cursor") {
		case "":
			fmt.Fprintf(w, `{"results":[{"id":"child","section_id":"section","parent_id":"parent","project_id":%q,"content":"title + @tag","description":" report\n🚀 ","labels":["Keep Me"],"priority":4,"checked":false,"is_deleted":false}],"next_cursor":%q}`, project, cursor)
		case cursor:
			fmt.Fprintf(w, `{"results":[{"id":"parent","parent_id":null,"section_id":null,"project_id":%q,"content":"parent","description":"","labels":[],"priority":1,"checked":false,"is_deleted":false}],"next_cursor":null}`, project)
		default:
			t.Errorf("cursor did not roundtrip: %q", r.URL.Query().Get("cursor"))
			w.WriteHeader(http.StatusBadRequest)
		}
	})
	got, err := c.ListTasks(context.Background(), project)
	if err != nil || len(got) != 2 || got[0].ID != "child" || got[1].ID != "parent" ||
		got[0].ParentID != "parent" || got[0].SectionID != "section" ||
		got[0].ProjectID != project || got[0].Content != "title + @tag" ||
		got[0].Description != " report\n🚀 " || len(got[0].Labels) != 1 || got[0].Labels[0] != "Keep Me" {
		t.Fatalf("expected preserved task pages, got %+v, %v", got, err)
	}
}

func TestProjectSectionAndCommentReads(t *testing.T) {
	const pid = "Pr+/ %"
	const cid = "C/%?"
	const project = `{"id":"Pr+/ %","parent_id":"0000000","name":"Project +","description":" details\n","creator_uid":"000002","created_at":null,"updated_at":"2026-04-01T02:03:04Z"}`
	const section = `{"id":"section","project_id":"Pr+/ %","name":"Backlog","description":null,"is_archived":false,"is_deleted":false}`
	const comment = `{"id":"C/%?","posted_uid":"000032","posted_at":"2026-04-01T02:03:04.1Z","content":" Original +\n! ","file_attachment":{"file_name":"🚀.txt"}}`
	c := fixture(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.EscapedPath() {
		case "/api/v1/projects/Pr+%2F%20%25":
			fmt.Fprint(w, project)
		case "/api/v1/projects":
			fmt.Fprintf(w, `{"results":[%s],"next_cursor":null}`, project)
		case "/api/v1/sections/section":
			fmt.Fprint(w, section)
		case "/api/v1/sections":
			if r.URL.Query().Get("project_id") != pid {
				t.Errorf("section project query: %s", r.URL)
			}
			fmt.Fprintf(w, `{"results":[%s],"next_cursor":null}`, section)
		case "/api/v1/comments/C%2F%25%3F":
			fmt.Fprint(w, comment)
		case "/api/v1/comments":
			switch r.URL.Query().Get("task_id") {
			case "task /+":
				if r.URL.Query().Get("project_id") != "" {
					t.Errorf("mixed comment scopes: %s", r.URL)
				}
				fmt.Fprintf(w, `{"results":[%s],"next_cursor":null}`, comment)
			case "":
				if r.URL.Query().Get("project_id") != pid {
					t.Errorf("wrong comment project: %s", r.URL)
				}
				fmt.Fprint(w, `{"results":[{"id":"other","file_attachment":{"file_name":"only.txt"}}],"next_cursor":null}`)
			default:
				t.Errorf("wrong task comment scope: %s", r.URL)
			}
		case "/api/v1/tasks/task":
			fmt.Fprint(w, `{"id":"task","project_id":"Pr+/ %","parent_id":null,"section_id":null,"is_deleted":false,"checked":false,"content":"title","description":"","priority":1,"labels":[]}`)
		default:
			t.Errorf("unexpected route: %s", r.URL)
			w.WriteHeader(404)
		}
	})
	ctx := context.Background()
	p, err := c.GetProject(ctx, pid)
	if err != nil || p.ID != pid || p.ParentID != "0000000" || p.CreatorID != "000002" ||
		p.CreatedAt != nil || p.UpdatedAt == nil || *p.UpdatedAt != "2026-04-01T02:03:04Z" ||
		p.Description == nil || *p.Description != " details\n" {
		t.Fatalf("project: %+v %v", p, err)
	}
	projects, err := c.ListProjects(ctx)
	if err != nil || len(projects) != 1 || projects[0].ID != pid {
		t.Fatalf("projects: %+v %v", projects, err)
	}
	s, err := c.GetSection(ctx, "section")
	if err != nil || s.Name != "Backlog" || s.ProjectID != pid || s.Description != nil {
		t.Fatalf("section: %+v %v", s, err)
	}
	sections, err := c.ListSections(ctx, pid)
	if err != nil || len(sections) != 1 || sections[0] != s {
		t.Fatalf("sections: %+v %v", sections, err)
	}
	task, err := c.GetTask(ctx, "task")
	if err != nil || task.ID != "task" || task.ParentID != "" || task.SectionID != "" {
		t.Fatalf("task: %+v %v", task, err)
	}
	priority, err := task.TrackingPriority()
	if err != nil || priority != 4 {
		t.Fatalf("REST priority 1: %v, %v", priority, err)
	}
	note, err := c.GetComment(ctx, cid)
	if err != nil || note.ID != cid || note.Scope != (CommentScope{}) ||
		note.Content == nil || *note.Content != " Original +\n! " || note.PostedAt == nil ||
		*note.PostedAt != "2026-04-01T02:03:04.1Z" || !strings.Contains(string(note.Attachment), "🚀.txt") {
		t.Fatalf("comment: %+v %v", note, err)
	}
	if source := note.Provenance(); source.Source != "external" || source.Author != "000032" ||
		source.Reference != "todoist:comment:"+cid {
		t.Fatalf("comment provenance: %+v", source)
	}
	for _, scope := range []CommentScope{{TaskID: "task /+"}, {ProjectID: pid}} {
		comments, err := c.ListComments(ctx, scope)
		if err != nil || len(comments) != 1 || comments[0].Scope != scope ||
			(scope.TaskID != "" && (comments[0].ID != cid || *comments[0].Content != *note.Content)) ||
			(scope.ProjectID != "" && (comments[0].ID != "other" || comments[0].Content != nil || comments[0].PostedAt != nil)) {
			t.Fatalf("scoped comments: %+v %v", comments, err)
		}
	}
}

func TestTodoistRejectsInvalidInputBeforeHTTP(t *testing.T) {
	for _, origin := range []string{"http://example.test", "http://[", "https://user:pass@example.test", "https://example.test/prefix",
		"https://example.test?query=1", "https://example.test#fragment", "//example.test", "ftp://example.test"} {
		if _, err := NewClient(fixtureToken, origin); !errors.Is(err, ErrInvalid) || err.Error() != ErrInvalid.Error() {
			t.Fatalf("invalid origin reported %v", err)
		}
	}
	for _, token := range []string{"", "line\nbreak", "space in token", "nonASCII🚀"} {
		if _, err := NewClient(token, ""); !errors.Is(err, ErrInvalid) {
			t.Fatalf("invalid token: %v", err)
		}
	}
	c, err := NewClient(fixtureToken, "")
	if err != nil || c.origin.String() != "https://api.todoist.com" || c.http.Timeout != 15*time.Second {
		t.Fatalf("wrong default origin or timeout: %v", err)
	}
	ctx := context.Background()
	for _, id := range []ResourceID{"", "tmp-optimistic", " leading", ".", "..", "line\nfeed", "\xff"} {
		if _, err := c.GetTask(ctx, id); !errors.Is(err, ErrInvalid) {
			t.Fatalf("invalid ID: %v", err)
		}
	}
	if _, err := c.ListTasks(ctx, ""); !errors.Is(err, ErrInvalid) {
		t.Fatalf("unscoped task list: %v", err)
	}
	if _, err := c.ListSections(ctx, ""); !errors.Is(err, ErrInvalid) {
		t.Fatalf("unscoped section list: %v", err)
	}
	for _, scope := range []CommentScope{{}, {TaskID: "task", ProjectID: "project"}, {TaskID: "tmp-optimistic"}} {
		if _, err := c.ListComments(ctx, scope); !errors.Is(err, ErrInvalid) {
			t.Fatalf("invalid comment scope: %v", err)
		}
	}
	if _, err := (Task{Priority: 0}).TrackingPriority(); !errors.Is(err, ErrInvalid) {
		t.Fatalf("invalid priority: %v", err)
	}
	if _, err := c.request(ctx, "invalid method", "tasks", "", nil, ""); !errors.Is(err, ErrInvalid) {
		t.Fatalf("request construction did not fail closed: %v", err)
	}
}

func TestPaginationFailsWithoutPartialSnapshot(t *testing.T) {
	const activeProject = `{"id":"project","name":"Active"}`
	for _, scenario := range []struct {
		name  string
		body  string
		count int
		want  error
	}{
		{"malformed", `{"results":[`, 1, ErrProtocol},
		{"missing results", `{"next_cursor":null}`, 1, ErrProtocol},
		{"missing cursor", `{"results":[]}`, 1, ErrProtocol},
		{"numeric cursor", `{"results":[],"next_cursor":1}`, 1, ErrProtocol},
		{"duplicate object keys", `{"results":[],"results":[],"next_cursor":null}`, 1, ErrProtocol},
		{"duplicate row", `{"results":[` + activeProject + `],"next_cursor":"another"}`, 2, ErrProtocol},
		{"repeated cursor", `{"results":[],"next_cursor":"repeat"}`, 2, ErrProtocol},
		{"oversized page", strings.Repeat(" ", maxResponse+1), 1, ErrLimit},
		{"page size breach", `{"results":[` + strings.Repeat(activeProject+",", pageSize) + activeProject + `],"next_cursor":null}`, 1, ErrProtocol},
		{"placeholder row", `{"results":[{"id":"tmp-ui","name":"Temporary"}],"next_cursor":null}`, 1, ErrProtocol},
		{"numeric id", `{"results":[{"id":9007199254740993,"name":"Number"}],"next_cursor":null}`, 1, ErrProtocol},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			var requests atomic.Int32
			c := fixture(t, func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				fmt.Fprint(w, scenario.body)
			})
			got, err := c.ListProjects(context.Background())
			if !errors.Is(err, scenario.want) || got != nil || requests.Load() != int32(scenario.count) {
				t.Fatalf("expected bounded failure %v after %d requests, got %+v %v after %d", scenario.want, scenario.count, got, err, requests.Load())
			}
		})
	}
	for _, scenario := range []struct {
		name    string
		padding string
		count   int
	}{
		{"page budget", "", maxPages},
		{"total-byte budget", strings.Repeat(" ", maxResponse-100), maxListBytes/maxResponse + 1},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			var requests atomic.Int32
			c := fixture(t, func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprintf(w, `{"results":[],"next_cursor":%q}%s`, strconv.Itoa(int(requests.Add(1))), scenario.padding)
			})
			got, err := c.ListProjects(context.Background())
			if !errors.Is(err, ErrLimit) || got != nil || requests.Load() != int32(scenario.count) {
				t.Fatalf("expected response budget at %d requests, got %+v %v after %d", scenario.count, got, err, requests.Load())
			}
		})
	}
}

func TestTodoistRejectsUnexpectedScopeAndIncompleteHierarchy(t *testing.T) {
	ctx := context.Background()
	c := fixture(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/tasks/bad":
			fmt.Fprint(w, `{"id":"bad","project_id":"project","parent_id":null,"is_deleted":false,"checked":false,"content":"task","description":"","priority":1,"labels":[]}`)
		case "/api/v1/tasks":
			fmt.Fprint(w, `{"results":[{"id":"task","project_id":"other","parent_id":null,"section_id":null,"is_deleted":false,"checked":false,"content":"task","description":"","priority":1,"labels":[]}],"next_cursor":null}`)
		case "/api/v1/sections":
			fmt.Fprint(w, `{"results":[{"id":"section","project_id":"other","name":"QA","is_archived":false,"is_deleted":false}],"next_cursor":null}`)
		default:
			fmt.Fprint(w, `{"id":"other","name":"Active"}`)
		}
	})
	if _, err := c.GetTask(ctx, "bad"); !errors.Is(err, ErrProtocol) {
		t.Fatalf("missing nullable section did not fail closed: %v", err)
	}
	if _, err := c.GetProject(ctx, "project"); !errors.Is(err, ErrProtocol) {
		t.Fatalf("wrong project lookup returned %v", err)
	}
	if _, err := c.ListTasks(ctx, "project"); !errors.Is(err, ErrProtocol) {
		t.Fatalf("wrong task scope returned %v", err)
	}
	if _, err := c.ListSections(ctx, "project"); !errors.Is(err, ErrProtocol) {
		t.Fatalf("wrong section scope returned %v", err)
	}
}

func TestTodoistRejectsRedirectsAndRedactsHTTPErrors(t *testing.T) {
	var reached atomic.Int32
	destination := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached.Add(1) }))
	t.Cleanup(destination.Close)
	retryAt := time.Date(2027, 1, 2, 3, 4, 5, 0, time.UTC)
	c := fixture(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/projects/redirect":
			w.Header().Set("Location", destination.URL+"?leak="+fixtureToken)
			w.WriteHeader(http.StatusTemporaryRedirect)
		case "/api/v1/projects/rate":
			w.Header().Set("Retry-After", retryAt.Format(http.TimeFormat))
			w.WriteHeader(http.StatusTooManyRequests)
		case "/api/v1/projects/rate-json":
			w.WriteHeader(http.StatusTooManyRequests)
			fmt.Fprintf(w, `{"error":%q,"error_extra":{"retry_after":10}}`, fixtureToken)
		case "/api/v1/projects/rate-delta":
			w.Header().Set("Retry-After", "42")
			w.WriteHeader(http.StatusTooManyRequests)
		default:
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprintf(w, `{"error":%q}`, fixtureToken)
		}
	})
	for _, scenario := range []struct {
		id     ResourceID
		status int
		delay  time.Duration
		at     time.Time
	}{
		{id: "redirect", status: 307},
		{id: "rate", status: 429, at: retryAt},
		{id: "rate-json", status: 429, delay: 10 * time.Second},
		{id: "rate-delta", status: 429, delay: 42 * time.Second},
		{id: fixtureToken, status: 403},
	} {
		_, err := c.GetProject(context.Background(), scenario.id)
		var failure *HTTPError
		if !errors.As(err, &failure) || failure.Status != scenario.status || failure.RetryAt != scenario.at ||
			failure.RetryAfter != scenario.delay || strings.Contains(err.Error(), fixtureToken) {
			t.Fatalf("HTTP failure: %#v / %v", failure, err)
		}
	}
	if reached.Load() != 0 {
		t.Fatal("unexpected redirect to a second host")
	}
}

func TestTodoistTransportFaults(t *testing.T) {
	for _, afterHeaders := range []bool{false, true} {
		t.Run(fmt.Sprintf("cancel after headers=%v", afterHeaders), func(t *testing.T) {
			entered := make(chan struct{})
			c := fixture(t, func(w http.ResponseWriter, r *http.Request) {
				if afterHeaders {
					fmt.Fprint(w, `{"id":`)
					w.(http.Flusher).Flush()
				}
				if !afterHeaders {
					close(entered)
				}
				<-r.Context().Done()
			})
			if afterHeaders {
				c.http.Transport = observingTransport{entered: entered}
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			out := make(chan error, 1)
			go func() { _, err := c.GetProject(ctx, "project"); out <- err }()
			<-entered
			cancel()
			if err := <-out; !errors.Is(err, context.Canceled) {
				t.Fatalf("expected cancellation: %v", err)
			}
		})
	}

	c := fixture(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/truncated") {
			w.Header().Set("Content-Length", "500")
			fmt.Fprint(w, `{"id":"truncated","name":"Project"}`)
			return
		}
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		conn.Close()
	})
	for _, id := range []ResourceID{"truncated", fixtureToken} {
		if _, err := c.GetProject(context.Background(), id); !errors.Is(err, ErrTransport) ||
			strings.Contains(err.Error(), fixtureToken) {
			t.Fatalf("transport failure: %v", err)
		}
	}
	if _, err := c.ListProjects(context.Background()); !errors.Is(err, ErrTransport) {
		t.Fatalf("list transport loss: %v", err)
	}
}

type observingTransport struct {
	entered chan struct{}
}

func (t observingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	response, err := http.DefaultTransport.RoundTrip(r)
	if err == nil {
		response.Body = &observedRead{ReadCloser: response.Body, entered: t.entered}
	}
	return response, err
}

type observedRead struct {
	io.ReadCloser
	entered chan struct{}
}

func (body *observedRead) Read(p []byte) (int, error) {
	if body.entered != nil {
		close(body.entered)
		body.entered = nil
	}
	return body.ReadCloser.Read(p)
}

func TestTaskPlacementRequiresNullOrOpaqueID(t *testing.T) {
	for _, field := range []string{"parent_id", "section_id"} {
		for _, tc := range []struct {
			name  string
			raw   string
			want  ResourceID
			valid bool
		}{
			{name: "omitted"},
			{name: "null", raw: "null", valid: true},
			{name: "opaque", raw: `"opaque+/ %"`, want: "opaque+/ %", valid: true},
			{name: "empty", raw: `""`},
			{name: "number", raw: "123"},
			{name: "placeholder", raw: `"tmp-unconfirmed"`},
		} {
			t.Run(field+"/"+tc.name, func(t *testing.T) {
				parent, section := "null", "null"
				if field == "parent_id" {
					parent = tc.raw
				} else {
					section = tc.raw
				}
				body := `{"id":"task","project_id":"project","content":"task","description":"","labels":[],"priority":1,"checked":false,"is_deleted":false`
				if parent != "" {
					body += `,"parent_id":` + parent
				}
				if section != "" {
					body += `,"section_id":` + section
				}
				c := fixture(t, func(w http.ResponseWriter, _ *http.Request) {
					fmt.Fprint(w, body+"}")
				})
				got, err := c.GetTask(context.Background(), "task")
				if !tc.valid {
					if !errors.Is(err, ErrProtocol) || got.ID != "" {
						t.Fatalf("malformed placement produced task %+v, %v", got, err)
					}
					return
				}
				var wantParent, wantSection ResourceID
				if field == "parent_id" {
					wantParent = tc.want
				} else {
					wantSection = tc.want
				}
				if err != nil || got.ParentID != wantParent || got.SectionID != wantSection {
					t.Fatalf("placement not preserved: %+v, %v", got, err)
				}
			})
		}
	}
}

func TestSectionLifecycleMustBeExplicit(t *testing.T) {
	ctx := context.Background()
	binding := map[tracking.Phase]ResourceID{tracking.PhaseBuild: "s"}
	for _, tc := range []struct {
		name                     string
		flags                    string
		archived, deleted, valid bool
	}{
		{name: "missing archived", flags: `,"is_deleted":false`},
		{name: "missing deleted", flags: `,"is_archived":false`},
		{name: "null archived", flags: `,"is_archived":null,"is_deleted":false`},
		{name: "null deleted", flags: `,"is_archived":false,"is_deleted":null`},
		{name: "string archived", flags: `,"is_archived":"false","is_deleted":false`},
		{name: "number deleted", flags: `,"is_archived":false,"is_deleted":0`},
		{name: "active", flags: `,"is_archived":false,"is_deleted":false`, valid: true},
		{name: "archived", flags: `,"is_archived":true,"is_deleted":false`, archived: true, valid: true},
		{name: "deleted", flags: `,"is_archived":false,"is_deleted":true`, deleted: true, valid: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := `{"id":"s","project_id":"project","name":"Build"` + tc.flags + "}"
			c := fixture(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/v1/sections" {
					fmt.Fprintf(w, `{"results":[%s],"next_cursor":null}`, body)
					return
				}
				fmt.Fprint(w, body)
			})
			got, getErr := c.GetSection(ctx, "s")
			list, listErr := c.ListSections(ctx, "project")
			if !tc.valid {
				if !errors.Is(getErr, ErrProtocol) || !errors.Is(listErr, ErrProtocol) || got.ID != "" || len(list) != 0 {
					t.Fatalf("invalid lifecycle evidence: get=%+v, %v; list=%+v, %v", got, getErr, list, listErr)
				}
				return
			}
			if getErr != nil || listErr != nil || len(list) != 1 || list[0] != got ||
				got.Archived != tc.archived || got.Deleted != tc.deleted {
				t.Fatalf("lifecycle flags not preserved: get=%+v, %v; list=%+v, %v", got, getErr, list, listErr)
			}
			b, err := BindSections("project", binding, list)
			if tc.archived || tc.deleted {
				if !errors.Is(err, GapBinding) {
					t.Fatalf("inactive section was bindable: %+v, %v", b, err)
				}
			} else if err != nil {
				t.Fatalf("active section could not bind: %v", err)
			}
		})
	}
}
