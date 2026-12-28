package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/contribyard/shipit/internal/tracking"
)

// daemonRecord is the methods a recording peer passed on to the daemon.
type daemonRecord struct {
	mu      sync.Mutex
	methods []string
}

// take returns the methods recorded since the last take.
func (r *daemonRecord) take() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	methods := r.methods
	r.methods = nil
	return methods
}

// recorded puts a peer in front of f's daemon that records the method of
// every request before it passes the request on. rewrite, when it is not
// nil, may change the daemon's reply.
func (f cliFixture) recorded(t *testing.T, name string, rewrite func(method string, reply []byte) []byte) (cliFixture, *daemonRecord) {
	t.Helper()
	proxy, listener := f.withPeer(t, name)
	record := &daemonRecord{}
	go func() {
		for {
			conn, err := listener.AcceptUnix()
			if err != nil {
				return
			}
			raw, err := bufio.NewReader(conn).ReadBytes('\n')
			req := requestFrame{raw: raw}
			if err == nil && json.Unmarshal(raw, &req) == nil {
				record.mu.Lock()
				record.methods = append(record.methods, req.Method)
				record.mu.Unlock()
				if reply, err := forwardFrame(f.run, req); err == nil {
					if rewrite != nil {
						reply = rewrite(req.Method, reply)
					}
					_ = replyFrame(conn, reply)
				}
			}
			_ = conn.Close()
		}
	}()
	return proxy, record
}

// publishedSchema is every JSON Schema keyword a card tool may publish. A
// keyword that is not here fails the decoding, so none is published that
// the tests below do not break.
type publishedSchema struct {
	Type                 string                      `json:"type"`
	Description          string                      `json:"description"`
	Properties           map[string]*publishedSchema `json:"properties"`
	Required             []string                    `json:"required"`
	AdditionalProperties *bool                       `json:"additionalProperties"`
	Enum                 []string                    `json:"enum"`
	Minimum              *int64                      `json:"minimum"`
	Maximum              *int64                      `json:"maximum"`
	MinLength            *int                        `json:"minLength"`
	MaxLength            *int                        `json:"maxLength"`
	MinItems             *int                        `json:"minItems"`
	MaxItems             *int                        `json:"maxItems"`
	Items                *publishedSchema            `json:"items"`
}

type schemaBreak struct {
	what  string
	value any
}

// breaks are values that break one constraint of s each, made from valid,
// a value that satisfies s and has every property s names.
func (s *publishedSchema) breaks(t *testing.T, at string, valid any) []schemaBreak {
	t.Helper()
	found := []schemaBreak{{at + " is null", nil}}
	switch s.Type {
	case "object":
		members, ok := valid.(map[string]any)
		if !ok || s.AdditionalProperties == nil || *s.AdditionalProperties {
			t.Fatalf("%s: the valid value %v is no object, or the schema allows other members", at, valid)
		}
		found = append(found, schemaBreak{at + " is a string", "x"}, schemaBreak{at + " is an array", []any{}})
		other := maps.Clone(members)
		other["unknown_member"] = 1
		found = append(found, schemaBreak{at + " has a member the schema does not name", other})
		for _, name := range s.Required {
			without := maps.Clone(members)
			delete(without, name)
			found = append(found, schemaBreak{at + " lacks " + name, without})
		}
		for _, name := range slices.Sorted(maps.Keys(s.Properties)) {
			value, given := members[name]
			if !given {
				t.Fatalf("%s: the valid value has no %s", at, name)
			}
			for _, broken := range s.Properties[name].breaks(t, at+"."+name, value) {
				changed := maps.Clone(members)
				changed[name] = broken.value
				found = append(found, schemaBreak{broken.what, changed})
			}
		}
	case "string":
		found = append(found, schemaBreak{at + " is a number", 7}, schemaBreak{at + " is an object", map[string]any{}})
		if s.Enum != nil {
			found = append(found, schemaBreak{at + " is outside the enumeration", "no such value"})
		}
		if s.MinLength != nil {
			found = append(found, schemaBreak{at + " is shorter than minLength", strings.Repeat("x", *s.MinLength-1)})
		}
		if s.MaxLength != nil {
			found = append(found, schemaBreak{at + " is longer than maxLength", strings.Repeat("x", *s.MaxLength+1)})
		}
	case "integer":
		found = append(found, schemaBreak{at + " is a string", "7"}, schemaBreak{at + " has a fraction", 1.5}, schemaBreak{at + " is a boolean", true})
		if s.Minimum != nil {
			found = append(found, schemaBreak{at + " is under the minimum", *s.Minimum - 1})
		}
		if s.Maximum != nil {
			found = append(found, schemaBreak{at + " is over the maximum", *s.Maximum + 1})
		}
	case "array":
		items, ok := valid.([]any)
		if !ok || len(items) == 0 || s.Items == nil {
			t.Fatalf("%s: the valid value %v is no array with an item, or the schema describes no item", at, valid)
		}
		found = append(found, schemaBreak{at + " is a string", "x"}, schemaBreak{at + " is an object", map[string]any{}})
		if s.MinItems != nil {
			found = append(found, schemaBreak{at + " has fewer than minItems", slices.Repeat(items[:1], *s.MinItems-1)})
		}
		if s.MaxItems != nil {
			found = append(found, schemaBreak{at + " has more than maxItems", slices.Repeat(items[:1], *s.MaxItems+1)})
		}
		for _, broken := range s.Items.breaks(t, at+"[0]", items[0]) {
			found = append(found, schemaBreak{broken.what, []any{broken.value}})
		}
	default:
		t.Fatalf("%s: the schema has type %q", at, s.Type)
	}
	return found
}

// Whatever a tool's published schema states is enforced before any daemon
// request, and answered as invalid params.
func TestMCPSchemaIsEnforcedBeforeTheDaemonCLI(t *testing.T) {
	f := newCLIFixture(t)
	stop := f.startDaemon(t, "daemon")
	defer stop(syscall.SIGTERM)
	owner := strings.Repeat("f", 64)
	successJSON[tracking.Project](t, f, "project", "create", "--project-id", owner, "--name", "Project")
	card := successJSON[tracking.Task](t, f, "task", "create", "--project-id", owner, "--title", "Card")
	proxy, record := f.recorded(t, "recording", nil)
	server := startMCP(t, proxy.command(t, mcpArgs("session", owner, card.ID, "fixture")...))
	// refused is a call that is answered -32602 without a daemon request.
	refused := func(what, tool string, arguments any) {
		t.Helper()
		record.take()
		reply := server.request("tools/call", map[string]any{"name": tool, "arguments": arguments})
		if requests := record.take(); reply.Error == nil || reply.Error.Code != -32602 || reply.Result != nil || len(requests) != 0 {
			t.Errorf("%s: %s with %v answered %.200s, error %+v, after the daemon requests %q", what, tool, arguments, reply.Result, reply.Error, requests)
		}
	}

	// What the review found, by name.
	const id = "00000000000000000000000000000000"
	many := make([]any, 17)
	for i := range many {
		many[i] = map[string]any{"id": fmt.Sprintf("%032x", i+1), "version": 1}
	}
	for _, c := range []struct {
		what, tool string
		arguments  map[string]any
	}{
		{"limit over its maximum", "artifact_list", map[string]any{"limit": 101}},
		{"limit under its minimum", "artifact_list", map[string]any{"limit": 0}},
		{"negative limit", "comment_list", map[string]any{"limit": -1}},
		{"limit over its maximum beside an artifact", "artifact_versions", map[string]any{"artifact_id": id, "limit": 101}},
		{"priority over its maximum", "task_create", map[string]any{"title": "Schema nine", "priority": 9}},
		{"priority under its minimum", "task_create", map[string]any{"title": "Schema zero", "priority": 0}},
		{"kind outside its enumeration", "inbox_create", map[string]any{"kind": "no such kind", "message": "x"}},
		{"more artifacts than maxItems", "inbox_create", map[string]any{"kind": "notification", "message": "x", "artifacts": many}},
		{"artifact version under its minimum", "inbox_create", map[string]any{"kind": "notification", "message": "x", "artifacts": []any{map[string]any{"id": id, "version": 0}}}},
		{"artifact without its id", "inbox_create", map[string]any{"kind": "notification", "message": "x", "artifacts": []any{map[string]any{"version": 1}}}},
		{"version under its minimum", "artifact_read", map[string]any{"artifact_id": id, "version": 0}},
		{"revision under its minimum", "task_move", map[string]any{"revision": 0, "phase": "build", "status": "queued"}},
		{"a label that is no string", "task_create", map[string]any{"title": "x", "labels": []any{"a", 1}}},
		{"an optional member that is null", "task_move", map[string]any{"revision": 1, "phase": "build", "status": "queued", "summary": nil}},
		{"a whole number the server cannot hold", "task_move", map[string]any{"revision": json.Number("18446744073709551616"), "phase": "build", "status": "queued"}},
	} {
		refused(c.what, c.tool, c.arguments)
	}

	// Every constraint of every published schema, broken one at a time.
	valid := map[string]map[string]any{
		"task_get":          {},
		"task_report":       {"revision": 1, "status": "running", "summary": "x", "to_phase": "build", "to_status": "queued"},
		"task_move":         {"revision": 1, "phase": "build", "status": "queued", "summary": "x"},
		"task_link_pr":      {"revision": 1, "pr_url": "https://github.com/example/widgets/pull/1"},
		"task_create":       {"title": "x", "original_report": "r", "phase": "backlog", "priority": 2, "labels": []any{"a"}, "pr_url": "https://github.com/example/widgets/pull/1"},
		"inbox_create":      {"kind": "notification", "message": "x", "action_hint": "h", "artifacts": []any{map[string]any{"id": id, "version": 1}}},
		"artifact_list":     {"cursor": "c", "limit": 5},
		"artifact_versions": {"artifact_id": id, "cursor": "c", "limit": 5},
		"artifact_read":     {"artifact_id": id, "version": 1},
		"decision_list":     {"cursor": "c", "limit": 5},
		"comment_list":      {"cursor": "c", "limit": 5},
	}
	var listed struct {
		Tools []struct {
			Name        string          `json:"name"`
			InputSchema json.RawMessage `json:"inputSchema"`
		} `json:"tools"`
	}
	sessionOK(t, json.Unmarshal(server.request("tools/list", nil).Result, &listed))
	broken, stated := 0, map[string]int{}
	for _, tool := range listed.Tools {
		var schema publishedSchema
		decoder := json.NewDecoder(bytes.NewReader(tool.InputSchema))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&schema); err != nil {
			t.Fatalf("%s publishes a keyword nothing here breaks: %v in %s", tool.Name, err, tool.InputSchema)
		}
		for _, keyword := range []string{"minimum", "maximum", "enum", "minLength", "maxItems", "required"} {
			stated[keyword] += strings.Count(string(tool.InputSchema), `"`+keyword+`":`)
		}
		for _, each := range schema.breaks(t, "arguments", valid[tool.Name]) {
			refused(each.what, tool.Name, each.value)
			broken++
		}
	}
	// The schemas state what the tools need: no required text may be empty.
	if len(listed.Tools) != 11 || broken < 150 || stated["minimum"] < 10 || stated["maximum"] < 5 || stated["enum"] != 1 ||
		stated["maxItems"] != 1 || stated["minLength"] < 10 {
		t.Fatalf("%d tools, %d broken constraints, stated %v", len(listed.Tools), broken, stated)
	}

	// At its bounds a value is no schema matter: the call reaches the daemon
	// and comes back as a tool result, whatever the daemon makes of it.
	sixteen := many[:16]
	for _, c := range []struct {
		tool      string
		arguments map[string]any
		failed    bool
		methods   []string
	}{
		{"artifact_list", map[string]any{"limit": 1}, false, []string{"artifact.list"}},
		{"comment_list", map[string]any{"limit": 100}, false, []string{"comment.list"}},
		{"task_create", map[string]any{"title": "Highest", "priority": 1}, false, []string{"task.create"}},
		{"task_create", map[string]any{"title": "Lowest", "priority": 4}, false, []string{"task.create"}},
		{"inbox_create", map[string]any{"kind": "notification", "message": "x", "artifacts": sixteen}, true, []string{"inbox.create"}},
		// What only the daemon knows stays its answer.
		{"task_move", map[string]any{"revision": 1, "phase": "no_such_phase", "status": "queued"}, true, []string{"task.move"}},
		{"task_report", map[string]any{"revision": 1, "status": "no_such_status", "summary": "x"}, true, []string{"task.report"}},
		{"task_create", map[string]any{"title": "x", "phase": "no_such_phase"}, true, []string{"task.create"}},
	} {
		record.take()
		text, failed := server.call(c.tool, c.arguments)
		if requests := record.take(); failed != c.failed || !slices.Equal(requests, c.methods) || failed && !strings.Contains(text, `"error":"`) {
			t.Errorf("%s with %v: failed %v, daemon requests %q, text %.200s", c.tool, c.arguments, failed, requests, text)
		}
	}
	if got := server.end(); got.code != 0 || got.errOut != "" {
		t.Fatalf("end of input = %+v", got)
	}
	// Nothing a refused call named exists.
	cards := successJSON[tracking.Page[tracking.Task]](t, f, "task", "list", "--project-id", owner)
	var titles []string
	for _, each := range cards.Items {
		titles = append(titles, each.Title)
	}
	slices.Sort(titles)
	inbox := successJSON[tracking.Page[tracking.InboxEntry]](t, f, "inbox", "list", "--project-id", owner)
	if !slices.Equal(titles, []string{"Card", "Highest", "Lowest"}) || len(inbox.Items) != 0 {
		t.Fatalf("cards %q, %d inbox entries: %s", titles, len(inbox.Items), fmt.Sprint(inbox.Items))
	}
}
