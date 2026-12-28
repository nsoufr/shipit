// Package mcp serves Model Context Protocol tools over a pair of streams:
// one JSON-RPC 2.0 message per line, as the stdio transport defines it. It
// knows nothing of the daemon; the caller supplies the tools.
package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"io"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// MaxMessageBytes bounds one incoming line, its newline included.
const MaxMessageBytes = 1 << 20

// An answer that nobody takes does not hold a server that is ending. It
// has interruptGrace to be taken once the context ended, which is within
// the half second Claude Code leaves a server between its interrupt and
// its kill, and drainGrace once the input ended, which is within the three
// seconds Codex leaves one.
const (
	interruptGrace = 250 * time.Millisecond
	drainGrace     = 2 * time.Second
)

// maxReadAhead bounds the requests that wait for the server, in bytes of
// their lines with lineCost more for each. Past it the server reads no
// further until it has taken one.
const (
	maxReadAhead = 4 * MaxMessageBytes
	lineCost     = 64
)

// ServerName is the name Shipit registers its server under in a harness.
const ServerName = "shipit"

// CardTools are the names of the card tools of shipit mcp, in the order
// the server lists them.
func CardTools() []string {
	return []string{"task_get", "task_report", "task_move", "task_link_pr", "task_create", "inbox_create",
		"artifact_list", "artifact_versions", "artifact_read", "decision_list", "comment_list"}
}

// The protocol versions the server speaks. Neither has JSON-RPC batches.
const (
	latestVersion = "2025-06-18"
	legacyVersion = "2024-11-05"
)

const (
	codeParse          = -32700
	codeInvalidRequest = -32600
	codeUnknownMethod  = -32601
	codeInvalidParams  = -32602
	codeInternal       = -32603
)

// Result is what a tool call returns to the model: one text and whether
// the call failed.
type Result struct {
	Text    string
	IsError bool
}

// Tool is one tool of a server. Call receives the arguments object as the
// client sent it, or {} without one, once it satisfies InputSchema. It
// returns an error only for arguments the tool still cannot accept, which
// the client is told as invalid params; every other failure is a Result
// with IsError.
type Tool struct {
	Name        string
	Description string
	// InputSchema is the JSON Schema of the arguments object, in the part
	// of JSON Schema the server enforces: see schema.
	InputSchema jsontext.Value
	// ReadOnly marks a tool that changes nothing.
	ReadOnly bool
	Call     func(ctx context.Context, arguments jsontext.Value) (Result, error)
}

// Server is the server's identity and its tools.
type Server struct {
	Name, Version string
	Tools         []Tool
}

// line is one line of input. An oversized one carries no data.
type line struct {
	data      []byte
	oversized bool
}

// Serve answers the requests on in, one at a time, with one line each on
// out, until in ends or ctx does. It writes nothing else to out, and each
// line with one Write. A request is not required to follow initialize: a
// client may probe first.
//
// A Write that does not return does not hold Serve once in or ctx ended:
// Serve returns after drainGrace or interruptGrace and writes no more. The
// Write itself cannot be interrupted, so it is left to the process's end,
// as is a Read of in that has not returned.
func (s Server) Serve(ctx context.Context, in io.Reader, out io.Writer) error {
	_, err := s.serve(ctx, in, out, time.After)
	return err
}

// serve is Serve with its clock. The channel it returns closes when the
// reader and the writer it started have ended.
func (s Server) serve(ctx context.Context, in io.Reader, out io.Writer, after func(time.Duration) <-chan time.Time) (<-chan struct{}, error) {
	raw, lines := make(chan line), make(chan line)
	ended, stop := make(chan struct{}), make(chan struct{})
	writes, written := make(chan []byte), make(chan error, 1)
	var readErr error
	var running sync.WaitGroup
	running.Go(func() {
		readErr = readLines(in, raw, stop)
		close(raw)
	})
	running.Go(func() { readAhead(raw, lines, ended, stop) })
	running.Go(func() {
		for answer := range writes {
			_, err := out.Write(answer)
			written <- err
		}
	})
	idle := make(chan struct{})
	go func() {
		running.Wait()
		close(idle)
	}()
	defer close(stop)
	defer close(writes)
	// A server whose context ended takes no further request, although one
	// may wait: the loop's condition decides, not the select.
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
		case next, open := <-lines:
			if !open {
				return idle, readErr
			}
			answer := s.answer(ctx, next)
			if answer == nil {
				continue
			}
			writes <- append(answer, '\n')
			if taken, err := awaitWrite(ctx, written, ended, after); err != nil {
				return idle, err
			} else if !taken && ctx.Err() == nil {
				// The input ended and nobody takes the answers.
				return idle, readErr
			}
		}
	}
	return idle, ctx.Err()
}

// awaitWrite waits until the answer in progress is written, and no longer
// than its grace once ctx or the input ended. It reports whether the
// answer was written, and the error of the Write.
func awaitWrite(ctx context.Context, written <-chan error, ended <-chan struct{}, after func(time.Duration) <-chan time.Time) (bool, error) {
	interrupted := ctx.Done()
	var late <-chan time.Time
	for {
		select {
		case err := <-written:
			return true, err
		case <-interrupted:
			interrupted, ended, late = nil, nil, after(interruptGrace)
		case <-ended:
			ended, late = nil, after(drainGrace)
		case <-late:
			return false, nil
		}
	}
}

// readAhead passes the lines of raw on in their order and keeps reading
// while the server is busy, so that the end of the input is seen while an
// answer waits to be taken. It closes ended when raw ended, and lines once
// the server has taken the last line.
func readAhead(raw <-chan line, lines chan<- line, ended chan<- struct{}, stop <-chan struct{}) {
	var held []line
	size := 0
	for raw != nil || len(held) != 0 {
		source, next, first := raw, chan<- line(nil), line{}
		if size >= maxReadAhead {
			source = nil
		}
		if len(held) != 0 {
			next, first = lines, held[0]
		}
		select {
		case received, open := <-source:
			if !open {
				raw = nil
				close(ended)
				continue
			}
			held, size = append(held, received), size+len(received.data)+lineCost
		case next <- first:
			held[0] = line{}
			held, size = held[1:], size-len(first.data)-lineCost
		case <-stop:
			return
		}
	}
	close(lines)
}

// readLines sends every line of in that is not blank, without its bound
// exceeded, until in ends or stop closes. A read after Serve returned is
// left to the process's end: a blocked read cannot be interrupted.
func readLines(in io.Reader, lines chan<- line, stop <-chan struct{}) error {
	reader := bufio.NewReader(in)
	for {
		var next line
		var err error
		for {
			var part []byte
			part, err = reader.ReadSlice('\n')
			if next.oversized = next.oversized || len(part) > MaxMessageBytes-len(next.data); next.oversized {
				next.data = nil
			} else {
				next.data = append(next.data, part...)
			}
			if !errors.Is(err, bufio.ErrBufferFull) {
				break
			}
		}
		if next.data = bytes.TrimSpace(next.data); next.oversized || len(next.data) != 0 {
			select {
			case lines <- next:
			case <-stop:
				return nil
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

var nullID = jsontext.Value("null")

// reply frames one member of a response. The ID is written as received,
// byte for byte: the encoder would respell a string's escapes.
func reply(id jsontext.Value, member string, value any) ([]byte, error) {
	data, err := json.Marshal(value)
	return slices.Concat([]byte(`{"jsonrpc":"2.0","id":`), id, []byte(`,"`+member+`":`), data, []byte("}")), err
}

func failure(id jsontext.Value, code int, message string) []byte {
	data, _ := reply(id, "error", rpcError{code, message})
	return data
}

// answer is the reply to one line, or nothing for a notification, a
// response and anything else that takes no answer.
func (s Server) answer(ctx context.Context, next line) []byte {
	if next.oversized {
		return failure(nullID, codeInvalidRequest, "Invalid Request: a message is at most "+strconv.Itoa(MaxMessageBytes)+" bytes")
	}
	raw := jsontext.Value(next.data)
	if !raw.IsValid() {
		return failure(nullID, codeParse, "Parse error")
	}
	var message map[string]jsontext.Value
	// A batch is an array: neither protocol version has batches.
	if raw.Kind() != '{' || json.Unmarshal(raw, &message) != nil {
		return failure(nullID, codeInvalidRequest, "Invalid Request")
	}
	var method string
	named := message["method"].Kind() == '"' && json.Unmarshal(message["method"], &method) == nil
	id, identified := message["id"]
	switch {
	case named && !identified:
		return nil // A notification is never answered.
	case !named && (message["result"] != nil || message["error"] != nil):
		return nil // A response to a request this server never sent.
	case !identified || id.Kind() != '"' && id.Kind() != '0':
		return failure(nullID, codeInvalidRequest, "Invalid Request")
	case !named || string(message["jsonrpc"]) != `"2.0"`:
		return failure(id, codeInvalidRequest, "Invalid Request")
	}
	result, problem := s.dispatch(ctx, method, message["params"])
	if problem != nil {
		return failure(id, problem.Code, problem.Message)
	}
	data, err := reply(id, "result", result)
	if err != nil {
		return failure(id, codeInternal, "Internal error")
	}
	return data
}

type toolDescription struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema jsontext.Value `json:"inputSchema"`
	Annotations *annotations   `json:"annotations,omitzero"`
}

type annotations struct {
	ReadOnlyHint bool `json:"readOnlyHint"`
}

type serverInfo struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

type initialized struct {
	ProtocolVersion string `json:"protocolVersion"`
	Capabilities    struct {
		Tools struct{} `json:"tools"`
	} `json:"capabilities"`
	ServerInfo serverInfo `json:"serverInfo"`
}

type content struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

func (s Server) dispatch(ctx context.Context, method string, params jsontext.Value) (any, *rpcError) {
	switch method {
	case "initialize":
		var requested struct {
			ProtocolVersion jsontext.Value `json:"protocolVersion"`
		}
		_ = json.Unmarshal(params, &requested)
		version := latestVersion
		if string(requested.ProtocolVersion) == `"`+legacyVersion+`"` {
			version = legacyVersion
		}
		return initialized{ProtocolVersion: version, ServerInfo: serverInfo{s.Name, s.Version}}, nil
	case "ping":
		return struct{}{}, nil
	case "tools/list":
		listed := make([]toolDescription, 0, len(s.Tools))
		for _, tool := range s.Tools {
			// A schema the server would not enforce is not published.
			if _, err := compile(tool.InputSchema); err != nil {
				return nil, &rpcError{codeInternal, "Internal error"}
			}
			description := toolDescription{Name: tool.Name, Description: tool.Description, InputSchema: tool.InputSchema}
			if tool.ReadOnly {
				description.Annotations = &annotations{ReadOnlyHint: true}
			}
			listed = append(listed, description)
		}
		return struct {
			Tools []toolDescription `json:"tools"`
		}{listed}, nil
	case "tools/call":
		var call struct {
			Name      string         `json:"name"`
			Arguments jsontext.Value `json:"arguments"`
		}
		if params.Kind() != '{' || json.Unmarshal(params, &call) != nil {
			return nil, &rpcError{codeInvalidParams, "Invalid params"}
		}
		index := slices.IndexFunc(s.Tools, func(tool Tool) bool { return tool.Name == call.Name })
		if index < 0 {
			return nil, &rpcError{codeInvalidParams, "Unknown tool: " + call.Name}
		}
		if call.Arguments == nil {
			call.Arguments = jsontext.Value("{}")
		}
		published, err := compile(s.Tools[index].InputSchema)
		if err != nil {
			return nil, &rpcError{codeInternal, "Internal error"}
		}
		if err := published.check("arguments", call.Arguments); err != nil {
			return nil, &rpcError{codeInvalidParams, "Invalid arguments: " + err.Error()}
		}
		result, err := s.Tools[index].Call(ctx, call.Arguments)
		if err != nil {
			return nil, &rpcError{codeInvalidParams, "Invalid arguments: " + err.Error()}
		}
		return struct {
			Content []content `json:"content"`
			IsError bool      `json:"isError"`
		}{[]content{{"text", strings.ToValidUTF8(result.Text, "\ufffd")}}, result.IsError}, nil
	}
	return nil, &rpcError{codeUnknownMethod, "Method not found"}
}
