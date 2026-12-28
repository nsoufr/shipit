package mcp

import (
	"bufio"
	"context"
	"encoding/json/jsontext"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"time"
)

// session serves tools over a pair of pipes, as a harness would start the
// server on its standard input and output.
type session struct {
	t     *testing.T
	in    *io.PipeWriter
	lines chan string
	done  chan error
}

func start(t *testing.T, ctx context.Context, tools ...Tool) *session {
	t.Helper()
	inRead, inWrite := io.Pipe()
	outRead, outWrite := io.Pipe()
	s := &session{t: t, in: inWrite, lines: make(chan string, 64), done: make(chan error, 1)}
	go func() {
		err := Server{Name: "shipit", Version: "1.2.3", Tools: tools}.Serve(ctx, inRead, outWrite)
		// A server that ended reads no more: later writes fail at once.
		_ = inRead.Close()
		_ = outWrite.Close()
		s.done <- err
	}()
	go func() {
		scanner := bufio.NewScanner(outRead)
		scanner.Buffer(nil, 4<<20)
		for scanner.Scan() {
			s.lines <- scanner.Text()
		}
		close(s.lines)
	}()
	t.Cleanup(func() { _ = inWrite.Close(); _ = outRead.Close() })
	return s
}

func (s *session) send(text string) {
	s.t.Helper()
	if _, err := io.WriteString(s.in, text); err != nil {
		s.t.Fatalf("send %q: %v", text, err)
	}
}

func (s *session) next() string {
	s.t.Helper()
	select {
	case line, ok := <-s.lines:
		if !ok {
			s.t.Fatal("the server closed its output")
		}
		return line
	case <-time.After(5 * time.Second):
		s.t.Fatal("the server did not answer")
	}
	return ""
}

// end closes the input and returns what Serve returned and every line it
// still wrote.
func (s *session) end() (error, []string) {
	s.t.Helper()
	_ = s.in.Close()
	var rest []string
	for line := range s.lines {
		rest = append(rest, line)
	}
	select {
	case err := <-s.done:
		return err, rest
	case <-time.After(5 * time.Second):
		s.t.Fatal("the server did not end with its input")
	}
	return nil, nil
}

func fixtureTools(calls *[]string) []Tool {
	return []Tool{
		{Name: "read_card", Description: "Read the card.", InputSchema: jsontext.Value("{\n  \"type\": \"object\"\n}"), ReadOnly: true,
			Call: func(_ context.Context, arguments jsontext.Value) (Result, error) {
				*calls = append(*calls, "read_card "+string(arguments))
				return Result{Text: "line one\nline \"two\" \xff"}, nil
			}},
		{Name: "write_card", Description: "Write the card.", InputSchema: jsontext.Value(`{"type":"object","required":["revision"]}`),
			Call: func(_ context.Context, arguments jsontext.Value) (Result, error) {
				*calls = append(*calls, "write_card "+string(arguments))
				if string(arguments) == `{"revision":0}` {
					return Result{}, errors.New("revision must be positive")
				}
				return Result{Text: `{"error":"conflict"}`, IsError: true}, nil
			}},
	}
}

const (
	latestInit = `"result":{"protocolVersion":"2025-06-18","capabilities":{"tools":{}},"serverInfo":{"name":"shipit","version":"1.2.3"}}}`
	legacyInit = `"result":{"protocolVersion":"2024-11-05","capabilities":{"tools":{}},"serverInfo":{"name":"shipit","version":"1.2.3"}}}`
	toolList   = `{"tools":[{"name":"read_card","description":"Read the card.","inputSchema":{"type":"object"},"annotations":{"readOnlyHint":true}},` +
		`{"name":"write_card","description":"Write the card.","inputSchema":{"type":"object","required":["revision"]}}]}`
)

func TestProtocol(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   string
		want []string
	}{
		{"initialize current", `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"fixture","version":"1"}}}`,
			[]string{`{"jsonrpc":"2.0","id":1,` + latestInit}},
		{"initialize legacy", `{"jsonrpc":"2.0","id":"a","method":"initialize","params":{"protocolVersion":"2024-11-05"}}`,
			[]string{`{"jsonrpc":"2.0","id":"a",` + legacyInit}},
		{"initialize newer", `{"jsonrpc":"2.0","id":2,"method":"initialize","params":{"protocolVersion":"2026-01-01"}}`,
			[]string{`{"jsonrpc":"2.0","id":2,` + latestInit}},
		{"initialize older", `{"jsonrpc":"2.0","id":2,"method":"initialize","params":{"protocolVersion":"2024-01-01"}}`,
			[]string{`{"jsonrpc":"2.0","id":2,` + latestInit}},
		{"initialize without a version", `{"jsonrpc":"2.0","id":2,"method":"initialize"}`,
			[]string{`{"jsonrpc":"2.0","id":2,` + latestInit}},
		{"initialize with a version of another type", `{"jsonrpc":"2.0","id":2,"method":"initialize","params":{"protocolVersion":7}}`,
			[]string{`{"jsonrpc":"2.0","id":2,` + latestInit}},
		{"codex probes before initialize", `{"jsonrpc":"2.0","id":0,"method":"server/discover","params":{}}` + "\n" +
			`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`,
			[]string{`{"jsonrpc":"2.0","id":0,"error":{"code":-32601,"message":"Method not found"}}`, `{"jsonrpc":"2.0","id":1,` + latestInit}},
		{"ping", `{"jsonrpc":"2.0","id":3,"method":"ping"}`, []string{`{"jsonrpc":"2.0","id":3,"result":{}}`}},
		{"tools before initialize", `{"jsonrpc":"2.0","id":4,"method":"tools/list"}`, []string{`{"jsonrpc":"2.0","id":4,"result":` + toolList + `}`}},
		{"tools with a cursor", `{"jsonrpc":"2.0","id":4,"method":"tools/list","params":{"cursor":"x"}}`, []string{`{"jsonrpc":"2.0","id":4,"result":` + toolList + `}`}},
		{"call", `{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"read_card","arguments":{}}}`,
			[]string{`{"jsonrpc":"2.0","id":5,"result":{"content":[{"type":"text","text":"line one\nline \"two\" ` + "\ufffd" + `"}],"isError":false}}`}},
		{"call without arguments", `{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"read_card","_meta":{"progressToken":1}}}`,
			[]string{`{"jsonrpc":"2.0","id":5,"result":{"content":[{"type":"text","text":"line one\nline \"two\" ` + "\ufffd" + `"}],"isError":false}}`}},
		{"call that fails", `{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"write_card","arguments":{"revision":3}}}`,
			[]string{`{"jsonrpc":"2.0","id":6,"result":{"content":[{"type":"text","text":"{\"error\":\"conflict\"}"}],"isError":true}}`}},
		{"invalid arguments", `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"write_card","arguments":{"revision":0}}}`,
			[]string{`{"jsonrpc":"2.0","id":7,"error":{"code":-32602,"message":"Invalid arguments: revision must be positive"}}`}},
		{"arguments of another type", `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"write_card","arguments":[1]}}`,
			[]string{`{"jsonrpc":"2.0","id":7,"error":{"code":-32602,"message":"Invalid arguments: arguments must be an object"}}`}},
		{"unknown tool", `{"jsonrpc":"2.0","id":8,"method":"tools/call","params":{"name":"task_delete","arguments":{}}}`,
			[]string{`{"jsonrpc":"2.0","id":8,"error":{"code":-32602,"message":"Unknown tool: task_delete"}}`}},
		{"call without a name", `{"jsonrpc":"2.0","id":8,"method":"tools/call","params":{"arguments":{}}}`,
			[]string{`{"jsonrpc":"2.0","id":8,"error":{"code":-32602,"message":"Unknown tool: "}}`}},
		{"call without params", `{"jsonrpc":"2.0","id":8,"method":"tools/call"}`,
			[]string{`{"jsonrpc":"2.0","id":8,"error":{"code":-32602,"message":"Invalid params"}}`}},
		{"call with params of another type", `{"jsonrpc":"2.0","id":8,"method":"tools/call","params":["read_card"]}`,
			[]string{`{"jsonrpc":"2.0","id":8,"error":{"code":-32602,"message":"Invalid params"}}`}},
		{"unknown method", `{"jsonrpc":"2.0","id":9,"method":"resources/list"}`,
			[]string{`{"jsonrpc":"2.0","id":9,"error":{"code":-32601,"message":"Method not found"}}`}},
		{"malformed JSON", `{"jsonrpc":"2.0","id":10,"method":`,
			[]string{`{"jsonrpc":"2.0","id":null,"error":{"code":-32700,"message":"Parse error"}}`}},
		{"text", `hello`, []string{`{"jsonrpc":"2.0","id":null,"error":{"code":-32700,"message":"Parse error"}}`}},
		{"two values on a line", `{"jsonrpc":"2.0","id":1,"method":"ping"} {"jsonrpc":"2.0","id":2,"method":"ping"}`,
			[]string{`{"jsonrpc":"2.0","id":null,"error":{"code":-32700,"message":"Parse error"}}`}},
		{"duplicate member", `{"jsonrpc":"2.0","id":1,"id":2,"method":"ping"}`,
			[]string{`{"jsonrpc":"2.0","id":null,"error":{"code":-32700,"message":"Parse error"}}`}},
		{"batch", `[{"jsonrpc":"2.0","id":11,"method":"ping"},{"jsonrpc":"2.0","id":12,"method":"ping"}]`,
			[]string{`{"jsonrpc":"2.0","id":null,"error":{"code":-32600,"message":"Invalid Request"}}`}},
		{"empty batch", `[]`, []string{`{"jsonrpc":"2.0","id":null,"error":{"code":-32600,"message":"Invalid Request"}}`}},
		{"scalar", `7`, []string{`{"jsonrpc":"2.0","id":null,"error":{"code":-32600,"message":"Invalid Request"}}`}},
		{"other JSON-RPC version", `{"jsonrpc":"1.0","id":13,"method":"ping"}`,
			[]string{`{"jsonrpc":"2.0","id":13,"error":{"code":-32600,"message":"Invalid Request"}}`}},
		{"no JSON-RPC version", `{"id":13,"method":"ping"}`,
			[]string{`{"jsonrpc":"2.0","id":13,"error":{"code":-32600,"message":"Invalid Request"}}`}},
		{"method of another type", `{"jsonrpc":"2.0","id":14,"method":7}`,
			[]string{`{"jsonrpc":"2.0","id":14,"error":{"code":-32600,"message":"Invalid Request"}}`}},
		{"no method and no id", `{"jsonrpc":"2.0"}`,
			[]string{`{"jsonrpc":"2.0","id":null,"error":{"code":-32600,"message":"Invalid Request"}}`}},
		{"null id", `{"jsonrpc":"2.0","id":null,"method":"ping"}`,
			[]string{`{"jsonrpc":"2.0","id":null,"error":{"code":-32600,"message":"Invalid Request"}}`}},
		{"object id", `{"jsonrpc":"2.0","id":{"n":1},"method":"ping"}`,
			[]string{`{"jsonrpc":"2.0","id":null,"error":{"code":-32600,"message":"Invalid Request"}}`}},
		{"boolean id", `{"jsonrpc":"2.0","id":true,"method":"ping"}`,
			[]string{`{"jsonrpc":"2.0","id":null,"error":{"code":-32600,"message":"Invalid Request"}}`}},
		{"string id is echoed as a string", `{"jsonrpc":"2.0","id":"7","method":"ping"}`, []string{`{"jsonrpc":"2.0","id":"7","result":{}}`}},
		{"escaped id is echoed as received", `{"jsonrpc":"2.0","id":"a\u0041\n","method":"ping"}`, []string{`{"jsonrpc":"2.0","id":"a\u0041\n","result":{}}`}},
		{"fractional id is echoed as received", `{"jsonrpc":"2.0","id":1.50,"method":"ping"}`, []string{`{"jsonrpc":"2.0","id":1.50,"result":{}}`}},
		{"large id is echoed as received", `{"jsonrpc":"2.0","id":123456789012345678901234567890,"method":"ping"}`,
			[]string{`{"jsonrpc":"2.0","id":123456789012345678901234567890,"result":{}}`}},
		{"surrounding space and blank lines", "\n  \r\n\t" + `{ "jsonrpc" : "2.0", "id" : 15, "method" : "ping" }` + "  \r\n\n", []string{`{"jsonrpc":"2.0","id":15,"result":{}}`}},
		{"initialized notification", `{"jsonrpc":"2.0","method":"notifications/initialized"}`, nil},
		{"other notification", `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":5}}`, nil},
		{"unknown notification", `{"jsonrpc":"2.0","method":"notifications/unheard-of"}`, nil},
		{"notification of another version", `{"jsonrpc":"1.0","method":"notifications/initialized"}`, nil},
		{"a call sent as a notification runs nothing", `{"jsonrpc":"2.0","method":"tools/call","params":{"name":"read_card","arguments":{}}}`, nil},
		{"a response is not answered", `{"jsonrpc":"2.0","id":16,"result":{}}`, nil},
		{"an error response is not answered", `{"jsonrpc":"2.0","id":16,"error":{"code":-1,"message":"x"}}`, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls []string
			s := start(t, t.Context(), fixtureTools(&calls)...)
			s.send(tc.in + "\n")
			err, got := s.end()
			if err != nil || !slices.Equal(got, tc.want) {
				t.Fatalf("Serve = %v, output\n%q\nwant\n%q", err, got, tc.want)
			}
			if strings.Contains(tc.name, "notification") && len(calls) != 0 {
				t.Fatalf("a notification called %q", calls)
			}
		})
	}
}

func TestToolReceivesItsArgumentsOnce(t *testing.T) {
	var calls []string
	s := start(t, t.Context(), fixtureTools(&calls)...)
	s.send(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"write_card","arguments":{"revision":3}}}` + "\n")
	s.next()
	s.send(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"read_card"}}` + "\n")
	s.next()
	if err, rest := s.end(); err != nil || len(rest) != 0 {
		t.Fatalf("Serve = %v, %q", err, rest)
	}
	if want := []string{`write_card {"revision":3}`, `read_card {}`}; !slices.Equal(calls, want) {
		t.Fatalf("calls = %q, want %q", calls, want)
	}
}

func TestOversizedLineIsRefusedAndTheNextOneServed(t *testing.T) {
	var calls []string
	s := start(t, t.Context(), fixtureTools(&calls)...)
	const refusal = `{"jsonrpc":"2.0","id":null,"error":{"code":-32600,"message":"Invalid Request: a message is at most 1048576 bytes"}}`
	// One byte over the limit, counting the newline, in a valid request.
	padding := strings.Repeat("x", MaxMessageBytes)
	s.send(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"read_card","arguments":{"pad":"` + padding + `"}}}` + "\n")
	if got := s.next(); got != refusal {
		t.Fatalf("oversized line answered %q", got)
	}
	// A line of exactly the limit is served.
	frame := `{"jsonrpc":"2.0","id":2,"method":"ping","params":{"pad":""}}`
	exact := strings.Replace(frame, `""`, `"`+strings.Repeat("y", MaxMessageBytes-len(frame)-1)+`"`, 1) + "\n"
	if len(exact) != MaxMessageBytes {
		t.Fatalf("fixture line has %d bytes", len(exact))
	}
	s.send(exact)
	if got := s.next(); got != `{"jsonrpc":"2.0","id":2,"result":{}}` {
		t.Fatalf("line at the limit answered %q", got)
	}
	// An oversized last line without a newline is refused too.
	s.send(strings.Repeat("z", MaxMessageBytes+1))
	err, rest := s.end()
	if err != nil || !slices.Equal(rest, []string{refusal}) || len(calls) != 0 {
		t.Fatalf("Serve = %v, output %q, calls %d", err, rest, len(calls))
	}
}

func TestLastLineWithoutNewlineIsServed(t *testing.T) {
	s := start(t, t.Context())
	s.send(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	err, rest := s.end()
	if err != nil || !slices.Equal(rest, []string{`{"jsonrpc":"2.0","id":1,"result":{"tools":[]}}`}) {
		t.Fatalf("Serve = %v, output %q", err, rest)
	}
}

func TestEveryMessageIsOneLine(t *testing.T) {
	var calls []string
	s := start(t, t.Context(), fixtureTools(&calls)...)
	s.send(`{"jsonrpc":"2.0","id":"multi\nline","method":"tools/list"}` + "\n" +
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"read_card"}}` + "\n" +
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"line\nbreak"}}` + "\n")
	err, got := s.end()
	if err != nil || len(got) != 3 {
		t.Fatalf("Serve = %v, %d lines: %q", err, len(got), got)
	}
	for _, line := range got {
		if !jsontext.Value(line).IsValid() || strings.ContainsAny(line, "\r\n") {
			t.Fatalf("not one JSON message on a line: %q", line)
		}
	}
}

func TestBrokenToolSchemaIsAnInternalError(t *testing.T) {
	s := start(t, t.Context(), Tool{Name: "broken", InputSchema: jsontext.Value(`{"type":`)})
	s.send(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}` + "\n")
	err, got := s.end()
	if err != nil || !slices.Equal(got, []string{`{"jsonrpc":"2.0","id":1,"error":{"code":-32603,"message":"Internal error"}}`}) {
		t.Fatalf("Serve = %v, output %q", err, got)
	}
}

// A result that cannot be written as JSON is an internal error on a whole
// line, never a part of a message.
func TestResultThatIsNotTextIsAnInternalError(t *testing.T) {
	s := start(t, t.Context(), Tool{Name: "named", Description: "Not text: \xff.", InputSchema: jsontext.Value(`{"type":"object"}`)})
	s.send(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}` + "\n")
	err, got := s.end()
	if err != nil || !slices.Equal(got, []string{`{"jsonrpc":"2.0","id":1,"error":{"code":-32603,"message":"Internal error"}}`}) {
		t.Fatalf("Serve = %v, output %q", err, got)
	}
}

func TestServeEndsWithItsContext(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	started := make(chan struct{})
	blocked := Tool{Name: "wait", InputSchema: jsontext.Value(`{"type":"object"}`), Call: func(ctx context.Context, _ jsontext.Value) (Result, error) {
		close(started)
		<-ctx.Done()
		return Result{Text: "interrupted", IsError: true}, nil
	}}
	s := start(t, ctx, blocked)
	s.send(`{"jsonrpc":"2.0","id":1,"method":"ping"}` + "\n")
	s.next()
	// Idle, with its input still open.
	cancel()
	select {
	case err := <-s.done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Serve = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("an idle server outlived its context")
	}

	// In a call, with a second request already waiting.
	ctx, cancel = context.WithCancel(t.Context())
	started = make(chan struct{})
	s = start(t, ctx, blocked)
	s.send(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"wait"}}` + "\n")
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("the tool was not called")
	}
	go func() { _, _ = io.WriteString(s.in, `{"jsonrpc":"2.0","id":2,"method":"ping"}`+"\n") }()
	cancel()
	select {
	case err := <-s.done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Serve = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a server in a call outlived its context")
	}
}

// A reader whose server already returned keeps the line it holds and
// reads no further: nobody is left to take it.
func TestReaderStopsWithItsServer(t *testing.T) {
	in := &countingReader{Reader: strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}` + "\n" + `{"jsonrpc":"2.0","id":2,"method":"ping"}` + "\n")}
	stop := make(chan struct{})
	close(stop)
	lines := make(chan line)
	if err := readLines(in, lines, stop); err != nil {
		t.Fatalf("readLines = %v", err)
	}
	select {
	case got := <-lines:
		t.Fatalf("a stopped reader delivered %q", got.data)
	default:
	}
	if in.reads != 1 {
		t.Fatalf("a stopped reader read %d times", in.reads)
	}
}

type countingReader struct {
	io.Reader
	reads int
}

func (r *countingReader) Read(p []byte) (int, error) {
	r.reads++
	return r.Reader.Read(p)
}

type failingWriter struct{ err error }

func (w failingWriter) Write([]byte) (int, error) { return 0, w.err }

type failingReader struct{ err error }

func (r failingReader) Read([]byte) (int, error) { return 0, r.err }

func TestServeReportsBrokenPipes(t *testing.T) {
	broken := errors.New("broken pipe")
	err := Server{}.Serve(t.Context(), strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`+"\n"), failingWriter{broken})
	if !errors.Is(err, broken) {
		t.Fatalf("write failure = %v", err)
	}
	var out strings.Builder
	err = Server{}.Serve(t.Context(), failingReader{broken}, &out)
	if !errors.Is(err, broken) || out.Len() != 0 {
		t.Fatalf("read failure = %v, output %q", err, out.String())
	}
}

func TestCardToolNames(t *testing.T) {
	want := []string{"task_get", "task_report", "task_move", "task_link_pr", "task_create", "inbox_create",
		"artifact_list", "artifact_versions", "artifact_read", "decision_list", "comment_list"}
	got := CardTools()
	if !slices.Equal(got, want) || ServerName != "shipit" {
		t.Fatalf("card tools = %q of %q", got, ServerName)
	}
	got[0] = "changed"
	if CardTools()[0] != "task_get" {
		t.Fatal("a caller changed the tool names")
	}
}
