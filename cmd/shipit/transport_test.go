package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/daemon"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/tracking"
)

type requestFrame struct {
	Method string         `json:"method"`
	Params map[string]any `json:"params"`
	raw    []byte
}

func (f cliFixture) withPeer(t *testing.T, name string) (cliFixture, *net.UnixListener) {
	t.Helper()
	f.run = filepath.Join(f.root, name)
	if err := os.Mkdir(f.run, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(f.run, "shipit.sock")
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Net: "unix", Name: path})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	if err := os.Chmod(path, 0600); err != nil {
		t.Fatal(err)
	}
	return f, listener
}

func servePeer(t *testing.T, listener *net.UnixListener,
	steps ...func(*net.UnixConn, requestFrame) error) func() {
	t.Helper()
	done := make(chan error, 1)
	go func() {
		for _, step := range steps {
			if err := listener.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
				done <- err
				return
			}
			conn, err := listener.AcceptUnix()
			if err != nil {
				done <- err
				return
			}
			_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
			raw, err := bufio.NewReader(conn).ReadBytes('\n')
			req := requestFrame{raw: raw}
			if err == nil {
				err = json.Unmarshal(raw, &req)
			}
			if err == nil {
				err = step(conn, req)
			}
			_ = conn.Close()
			if err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()

	return func() {
		t.Helper()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if err := listener.SetDeadline(time.Now().Add(25 * time.Millisecond)); err != nil {
			t.Fatal(err)
		}
		conn, err := listener.AcceptUnix()
		if err == nil {
			_ = conn.Close()
			t.Fatal("CLI retried or made an unexpected extra protocol request")
		}
		var netErr net.Error
		if !errors.As(err, &netErr) || !netErr.Timeout() {
			t.Fatalf("check extra connection: %v", err)
		}
	}
}

func forwardFrame(upstream string, req requestFrame) ([]byte, error) {
	dialer := net.Dialer{Timeout: 2 * time.Second}
	conn, err := dialer.Dial("unix", filepath.Join(upstream, "shipit.sock"))
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := conn.Write(req.raw); err != nil {
		return nil, err
	}
	return bufio.NewReader(conn).ReadBytes('\n')
}

func replyFrame(conn *net.UnixConn, frame []byte) error {
	_, err := conn.Write(frame)
	return err
}

func TestCLICASSingleAttemptWithConcurrentUpdate(t *testing.T) {
	f := newCLIFixture(t)
	stop := f.startDaemon(t, "daemon")
	defer stop(syscall.SIGTERM)
	owner := project.ID(strings.Repeat("a", 64))
	successJSON[tracking.Project](t, f, "project", "create", "--project-id", string(owner), "--name", "Project")
	task := successJSON[tracking.Task](t, f, "task", "create", "--project-id", string(owner), "--title", "Initial",
		"--original-report", "Immutable", "--priority", "2", "--label", "keep")
	proxy, listener := f.withPeer(t, "race")
	client := daemon.Client{RuntimeDir: f.run}
	await := servePeer(t, listener,
		func(conn *net.UnixConn, req requestFrame) error {
			if req.Method != "task.get" {
				return fmt.Errorf("first method = %q", req.Method)
			}
			frame, err := forwardFrame(f.run, req)
			if err != nil {
				return err
			}
			_, err = client.UpdateTask(t.Context(), owner, task.ID, 1, tracking.TaskDraft{
				Title: task.Title, Description: "Concurrent", Priority: task.Priority, Labels: task.Labels,
			})
			if err != nil {
				return err
			}
			return replyFrame(conn, frame)
		},
		func(conn *net.UnixConn, req requestFrame) error {
			if req.Method != "task.update" || req.Params["revision"] != float64(1) ||
				req.Params["description"] != "Immutable" || req.Params["title"] != "Patch" ||
				req.Params["priority"] != float64(2) || !reflectLabels(req.Params["labels"], "keep") {
				return fmt.Errorf("incorrect merge or CAS request: %s", req.Method)
			}
			frame, err := forwardFrame(f.run, req)
			if err != nil {
				return err
			}
			return replyFrame(conn, frame)
		})
	jsonError(t, proxy.call(t, "--json", "task", "update", "--project-id", string(owner), "--task-id", string(task.ID),
		"--revision", "1", "--title", "Patch"), 6, "conflict")
	await()

	stalePeer, listener := f.withPeer(t, "stale")
	await = servePeer(t, listener, func(conn *net.UnixConn, req requestFrame) error {
		if req.Method != "task.get" {
			return fmt.Errorf("stale revision unexpectedly sent %q", req.Method)
		}
		frame, err := forwardFrame(f.run, req)
		if err != nil {
			return err
		}
		return replyFrame(conn, frame)
	})
	jsonError(t, stalePeer.call(t, "--json", "task", "update", "--project-id", string(owner), "--task-id", string(task.ID),
		"--revision", "1", "--title", "Stale"), 6, "conflict")
	await()

	current := successJSON[tracking.Task](t, f, "task", "get", "--project-id", string(owner), "--task-id", string(task.ID))
	if current.Revision != 2 || current.Title != task.Title || current.Description != "Concurrent" || current.OriginalReport != task.OriginalReport {
		t.Fatalf("concurrent state = %#v", current)
	}
	current = successJSON[tracking.Task](t, f, "task", "update", "--project-id", string(owner), "--task-id", string(task.ID),
		"--revision", "2", "--label", "new", "--label", "labels")
	if current.Revision != 3 || current.Title != "Initial" || current.Description != "Concurrent" ||
		current.Priority != tracking.P2 || len(current.Labels) != 2 || current.Labels[0] != "new" || current.Labels[1] != "labels" {
		t.Fatalf("label patch = %#v", current)
	}
}

func reflectLabels(value any, label string) bool {
	labels, ok := value.([]any)
	return ok && len(labels) == 1 && labels[0] == label
}

func TestCLIUncertainWriteAndCancellation(t *testing.T) {
	f := newCLIFixture(t)
	stop := f.startDaemon(t, "daemon")
	defer stop(syscall.SIGTERM)
	owner := strings.Repeat("d", 64)
	successJSON[tracking.Project](t, f, "project", "create", "--project-id", owner, "--name", "Project")
	for _, tc := range []struct {
		peer    string
		mode    string
		method  string
		signal  os.Signal
		code    int
		errCode string
	}{
		{"lost", "lost", "task.create", nil, 7, "uncertain_write"},
		{"cancel-write", "hold", "task.create", syscall.SIGTERM, 7, "uncertain_write"},
		{"cancel-read", "hold", "health", os.Interrupt, 130, "canceled"},
	} {
		t.Run(tc.peer, func(t *testing.T) {
			proxy, listener := f.withPeer(t, tc.peer)
			received := make(chan error, 1)
			await := servePeer(t, listener, func(conn *net.UnixConn, req requestFrame) error {
				if req.Method != tc.method {
					err := fmt.Errorf("expected %q, got %q", tc.method, req.Method)
					received <- err
					return err
				}
				frame, err := forwardFrame(f.run, req)
				if err == nil && !bytes.Contains(frame, []byte(`"version":1`)) {
					err = errors.New("expected a completed upstream daemon response")
				}
				if err == nil && bytes.Contains(frame, []byte(`"error":`)) {
					err = errors.New("upstream daemon failed to apply fixture request")
				}
				received <- err
				if err == nil && tc.mode == "hold" {
					var one [1]byte
					_, _ = conn.Read(one[:])
				}
				return err
			})
			args := []string{"--json", "health"}
			if tc.method == "task.create" {
				args = []string{"--json", "task", "create", "--project-id", owner, "--title", tc.peer, "--original-report", "secret-marker"}
			}
			cmd := proxy.command(t, args...)
			got := runAndSignal(t, cmd, received, tc.signal)
			jsonError(t, got, tc.code, tc.errCode)
			if strings.Contains(got.errOut, "secret-marker") {
				t.Fatalf("request body leaked: %#v", got)
			}
			await()
		})
	}
	page := successJSON[tracking.Page[tracking.Task]](t, f, "task", "list", "--project-id", owner)
	seen := make(map[string]int)
	for _, item := range page.Items {
		seen[item.Title]++
	}
	if len(page.Items) != 2 || seen["lost"] != 1 || seen["cancel-write"] != 1 {
		t.Fatalf("write reconciliation = %#v", page)
	}
}

func runAndSignal(t *testing.T, cmd *exec.Cmd, received <-chan error, sig os.Signal) cliResult {
	t.Helper()
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	}()
	select {
	case err := <-received:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("request did not reach the peer")
	}
	if sig != nil {
		if err := cmd.Process.Signal(sig); err != nil {
			t.Fatal(err)
		}
	}
	code := 0
	if err := cmd.Wait(); err != nil {
		var exit *exec.ExitError
		if !errors.As(err, &exit) {
			t.Fatal(err)
		}
		code = exit.ExitCode()
	}
	return cliResult{code: code, out: stdout.String(), errOut: stderr.String()}
}

func TestCLITransportDiagnosticsAndTerminalOutput(t *testing.T) {
	f := newCLIFixture(t)
	owner := strings.Repeat("e", 64)
	proxy, listener := f.withPeer(t, "reply")
	tests := []struct {
		wire    string
		code    int
		errCode string
	}{
		{`{"version":1,"result":{"name":"secret-marker\u001b[2J"}}`, 1, "protocol_error"},
		{`{"version":1,"error":"unsupported_version"}`, 1, "protocol_error"},
		{`{"version":1,"error":"response_too_large"}`, 1, "response_too_large"},
		{`{"version":1,"error":"request_too_large"}`, 4, "request_too_large"},
		{`{"version":1,"error":"corrupt_store"}`, 1, "corrupt_store"},
		{`{"version":1,"error":"internal_error"}`, 1, "internal_error"},
	}
	steps := make([]func(*net.UnixConn, requestFrame) error, 0, len(tests)+3)
	for _, tc := range tests {
		steps = append(steps, func(conn *net.UnixConn, req requestFrame) error {
			if req.Method != "project.get" {
				return fmt.Errorf("diagnostic read method = %s", req.Method)
			}
			return replyFrame(conn, []byte(tc.wire+"\n"))
		})
	}

	opaque := "cursor\n\x1b[2J\u009b\u202e\U000e0001"
	record := tracking.Project{
		ID: project.ID(owner), Name: "Résumé \x1b[2J", Description: "Documentation\u0085",
		Revision: 1, CreatedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), UpdatedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
	}
	page := tracking.Page[tracking.Project]{Items: []tracking.Project{record}, NextCursor: opaque}
	first := func(conn *net.UnixConn, req requestFrame) error {
		if req.Method != "project.list" || req.Params["limit"] != float64(1) {
			return fmt.Errorf("wrong page request: %s", req.Method)
		}
		return json.NewEncoder(conn).Encode(map[string]any{"version": 1, "result": page})
	}
	steps = append(steps, first, first, func(conn *net.UnixConn, req requestFrame) error {
		if req.Method != "project.list" || req.Params["cursor"] != opaque {
			return fmt.Errorf("cursor did not round trip unchanged")
		}
		return replyFrame(conn, []byte("{\"version\":1,\"result\":{\"items\":[],\"next_cursor\":\"\"}}\n"))
	})

	await := servePeer(t, listener, steps...)
	for _, tc := range tests {
		got := proxy.call(t, "--json", "project", "get", "--project-id", owner)
		jsonError(t, got, tc.code, tc.errCode)
		if strings.Contains(got.errOut, "secret-marker") {
			t.Fatalf("internal reply leaked into diagnostics: %#v", got)
		}
	}
	if got := proxy.call(t, "project", "list", "--limit", "1"); got.code != 0 || got.errOut != "" ||
		!strings.Contains(got.out, "Résumé") || !strings.Contains(got.out, "Next cursor:") {
		t.Fatalf("human project page = %#v", got)
	} else {
		assertSafeText(t, got.out)
	}
	got := proxy.call(t, "--json", "project", "list", "--limit", "1")
	var parsed tracking.Page[tracking.Project]
	if got.code != 0 || got.errOut != "" || json.Unmarshal([]byte(got.out), &parsed) != nil ||
		parsed.NextCursor != opaque || len(parsed.Items) != 1 || parsed.Items[0] != record {
		t.Fatalf("JSON page = %#v / %#v", got, parsed)
	}
	assertSafeText(t, got.out)
	if strings.ContainsRune(got.out, '\U000e0001') || strings.ContainsRune(got.out, '\u0085') {
		t.Fatalf("unicode controls leaked: %q", got.out)
	}
	if got := proxy.call(t, "project", "list", "--cursor", parsed.NextCursor); got.code != 0 || got.errOut != "" || got.out != "No records\n" {
		t.Fatalf("end of project page = %#v", got)
	}
	await()

	stop := f.startDaemon(t, "daemon")
	defer stop(os.Interrupt)
	successJSON[tracking.Project](t, f, "project", "create", "--project-id", owner, "--name", "Project")
	if result := f.call(t, "task", "list", "--project-id", owner); result.code != 0 || result.errOut != "" || result.out != "No records\n" {
		t.Fatalf("task list = %#v", result)
	}
}
