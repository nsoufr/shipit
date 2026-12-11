package main

import (
	"bytes"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/tracking"
)

func TestExecutionControlCLISmoke(t *testing.T) {
	f := newCLIFixture(t)
	repo := filepath.Join(f.root, "repo")
	linked := filepath.Join(f.root, "linked")
	gitFixture(t, f.root, "init", "-q", repo)
	gitFixture(t, repo, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "--allow-empty", "-qm", "fixture")
	gitFixture(t, repo, "worktree", "add", "--detach", "-q", linked)
	stop := f.startDaemon(t, "daemon")
	p := successJSON[tracking.Project](t, f, "project", "create", "--repo", repo, "--name", "Execution")
	owner := string(p.ID)
	other := strings.Repeat("b", 64)
	successJSON[tracking.Project](t, f, "project", "create", "--project-id", other, "--name", "Other")
	task := successJSON[tracking.Task](t, f, "task", "create", "--project-id", owner, "--title", "Queued")
	if err := os.Mkdir(f.config, 0700); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(f.config, "config.json")
	if err := os.WriteFile(config, []byte(`{"version":1,"backend":"todoist"}`), 0600); err != nil {
		t.Fatal(err)
	}
	args := func(action string, opts ...string) []string {
		return append([]string{"project", "execution", action, "--project-id", owner}, opts...)
	}
	change := func(action, revision, actor string) []string {
		return args(action, "--revision", revision, "--actor", actor)
	}
	implicit := f.call(t, "--json", "project", "execution", "get", "--repo", repo)
	if implicit.code != 0 || !strings.Contains(implicit.out, `"revision":0`) ||
		!strings.Contains(implicit.out, `"state":"paused"`) || strings.Contains(implicit.out, "actor") || strings.Contains(implicit.out, "updated_at") {
		t.Fatalf("implicit control = %#v", implicit)
	}
	cmd := f.command(t, "project", "execution", "get")
	cmd.Dir = linked
	if got := runCommand(t, cmd); got.code != 0 || !strings.Contains(got.out, "paused") ||
		!strings.Contains(got.out, "revision 0") || !strings.Contains(got.out, owner) {
		t.Fatalf("default from linked worktree = %#v", got)
	}
	def := successJSON[tracking.ExecutionControl](t, f, change("pause", "0", "explicit")...)
	if def != (tracking.ExecutionControl{ProjectID: p.ID, State: tracking.ExecutionPaused}) {
		t.Fatalf("implicit pause replay = %+v", def)
	}
	unsafe := "Operator\x1b[2J\n\u202e\u009b"
	enabled := successJSON[tracking.ExecutionControl](t, f, change("enable", "0", unsafe)...)
	if enabled.State != tracking.ExecutionEnabled || enabled.Revision != 1 || enabled.ProjectID != p.ID ||
		enabled.Actor != unsafe || enabled.UpdatedAt.IsZero() {
		t.Fatalf("enabled = %+v", enabled)
	}
	for _, prefix := range [][]string{nil, {"--json"}} {
		got := f.call(t, append(prefix, args("get")...)...)
		assertSafeText(t, got.out)
		if got.code != 0 || !strings.Contains(got.out, "Operator") || !strings.Contains(got.out, "enabled") {
			t.Fatalf("output = %#v", got)
		}
	}
	jsonError(t, f.call(t, append([]string{"--json"}, change("enable", "0", unsafe)...)...), 6, "conflict")
	if replay := successJSON[tracking.ExecutionControl](t, f, change("enable", "1", "another actor")...); replay != enabled {
		t.Fatalf("replay changed last effective actor/time: %+v", replay)
	}
	jsonError(t, f.call(t, "--json", "project", "execution", "get", "--project-id", strings.Repeat("c", 64)), 5, "not_found")
	otherControl := successJSON[tracking.ExecutionControl](t, f, "project", "execution", "get", "--project-id", other)
	if otherControl.State != tracking.ExecutionPaused || otherControl.Revision != 0 {
		t.Fatalf("control leaked to another project: %+v", otherControl)
	}

	proxy, listener := f.withPeer(t, "execution-lost")
	lost := servePeer(t, listener, func(_ *net.UnixConn, req requestFrame) error {
		if req.Method != "project.execution.pause" || req.Params["project_id"] != owner ||
			req.Params["revision"] != float64(1) || req.Params["actor"] != "auditor" {
			return fmt.Errorf("unexpected forwarded pause: %+v", req)
		}
		_, err := forwardFrame(f.run, req)
		return err
	})
	jsonError(t, proxy.call(t, append([]string{"--json"}, change("pause", "1", "auditor")...)...), 7, "uncertain_write")
	lost()
	paused := successJSON[tracking.ExecutionControl](t, f, args("get")...)
	if paused.State != tracking.ExecutionPaused || paused.Revision != 2 || paused.Actor != "auditor" ||
		paused.UpdatedAt.Before(enabled.UpdatedAt) {
		t.Fatalf("lost result reconciliation = %+v", paused)
	}
	stop(syscall.SIGTERM)
	stop = f.startDaemon(t, "daemon")
	if reopened := successJSON[tracking.ExecutionControl](t, f, args("get")...); reopened != paused {
		t.Fatalf("reopened state = %+v", reopened)
	}
	if err := os.Remove(config); err != nil {
		t.Fatal(err)
	}
	if got := successJSON[tracking.Task](t, f, "task", "get", "--project-id", owner, "--task-id", string(task.ID)); !reflect.DeepEqual(got, task) {
		t.Fatalf("control changed task authority: %+v", got)
	}
	stop(syscall.SIGTERM)
}

func TestExecutionControlCLIArgumentsWithoutDaemon(t *testing.T) {
	f := newCLIFixture(t)
	for _, tc := range []struct {
		args []string
		text string
	}{
		{[]string{"project", "--help"}, "project execution"},
		{[]string{"project", "execution"}, "<get|enable|pause>"},
		{[]string{"project", "execution", "help"}, "<get|enable|pause>"},
		{[]string{"project", "execution", "enable", "--help"}, "--revision N --actor LABEL"},
		{[]string{"project", "execution", "pause", "-h"}, "--revision N --actor LABEL"},
		{[]string{"project", "execution", "get", "-h"}, "--project-id ID | --repo DIR"},
	} {
		got := f.call(t, tc.args...)
		if got.code != 0 || !strings.Contains(got.out, tc.text) || got.errOut != "" {
			t.Errorf("help %v = %#v", tc.args, got)
		}
	}
	for _, args := range [][]string{
		{"go"},
		{"get", "--revision", "0"},
		{"get", "--repo", ""},
		{"get", "--project-id", "", "--repo", "."},
		{"get", "--", "extra"},
		{"enable", "--actor", "operator"},
		{"pause", "--revision", "0"},
		{"enable", "--revision=-1", "--actor", "operator"},
		{"enable", "--revision=18446744073709551616", "--actor", "operator"},
		{"enable", "--revision=garbage", "--actor", "operator"},
		{"enable", "--revision", "0", "--revision", "1", "--actor", "operator"},
		{"pause", "--revision", "0", "--actor", "operator", "--actor", "again"},
	} {
		jsonError(t, f.call(t, append([]string{"--json", "project", "execution"}, args...)...), 2, "invalid_arguments")
	}
	owner := strings.Repeat("a", 64)
	jsonError(t, f.call(t, "--json", "project", "execution", "get", "--project-id", owner), 3, "unavailable")
	jsonError(t, f.call(t, "--json", "project", "execution", "get", "--project-id", "invalid"), 4, "invalid_input")
	jsonError(t, f.call(t, "--json", "project", "execution", "pause", "--project-id", owner, "--revision", "0", "--actor", " "), 4, "invalid_input")
	if err := os.Mkdir(f.config, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.config, "config.json"), []byte(`{"version":1,"backend":"invalid"}`), 0600); err != nil {
		t.Fatal(err)
	}
	jsonError(t, f.call(t, "--json", "project", "execution", "get", "--project-id", owner), 1, "configuration_error")
}

func TestExecutionControlCLITransport(t *testing.T) {
	f := newCLIFixture(t)
	owner := strings.Repeat("a", 64)
	mutation := []string{"--json", "project", "execution", "enable", "--project-id", owner, "--revision", "0", "--actor", "author"}
	get := []string{"--json", "project", "execution", "get", "--project-id", owner}
	t.Run("wrong mutation result", func(t *testing.T) {
		proxy, listener := f.withPeer(t, "execution-malformed")
		wait := servePeer(t, listener, func(conn *net.UnixConn, req requestFrame) error {
			frame := fmt.Sprintf("{\"version\":1,\"result\":{\"project_id\":%q,\"state\":\"enabled\",\"revision\":1,\"actor\":\"other\",\"updated_at\":\"2026-01-01T00:00:00Z\"}}\n", owner)
			return replyFrame(conn, []byte(frame))
		})
		jsonError(t, proxy.call(t, mutation...), 7, "uncertain_write")
		wait()
	})
	for _, tc := range []struct {
		name    string
		args    []string
		method  string
		code    int
		problem string
	}{
		{"get canceled", get, "project.execution.get", 130, "canceled"},
		{"dispatched enable canceled", mutation, "project.execution.enable", 7, "uncertain_write"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			proxy, listener := f.withPeer(t, tc.name)
			received := make(chan struct{})
			waitPeer := servePeer(t, listener, func(conn *net.UnixConn, req requestFrame) error {
				if req.Method != tc.method {
					return fmt.Errorf("unexpected method %q", req.Method)
				}
				close(received)
				_, err := io.Copy(io.Discard, conn)
				return err
			})
			cmd := proxy.command(t, tc.args...)
			var stdout, stderr bytes.Buffer
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			if flowControlArgs(tc.args) {
				controlTestTTY(t, cmd)
			}
			wait := startPipeCommand(t, cmd)
			select {
			case <-received:
			case <-time.After(3 * time.Second):
				t.Fatal("command failed to dispatch before signal")
			}
			if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
				t.Fatal(err)
			}
			code := wait()
			diagnostic := stderr.String()
			if _, rest, found := strings.Cut(diagnostic, "Type yes to confirm: "); found {
				diagnostic = rest
			}
			jsonError(t, cliResult{code: code, out: stdout.String(), errOut: diagnostic}, tc.code, tc.problem)
			waitPeer()
		})
	}
	t.Run("non-interactive closed output cannot commit", func(t *testing.T) {
		stop := f.startDaemon(t, "daemon")
		defer stop(syscall.SIGTERM)
		successJSON[tracking.Project](t, f, "project", "create", "--project-id", owner, "--name", "Execution output")
		cmd := f.command(t, mutation...)
		var stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = closedReaderPipe(t), &stderr
		jsonError(t, cliResult{code: startPipeCommand(t, cmd)(), errOut: stderr.String()}, 4, "interactive_confirmation_required")
		current := successJSON[tracking.ExecutionControl](t, f, get[1:]...)
		if current.State != tracking.ExecutionPaused || current.Revision != 0 || current.Actor != "" {
			t.Fatalf("closed result output bypassed confirmation: %+v", current)
		}
	})
}
