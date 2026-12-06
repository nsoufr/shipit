package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/tracking"
	"golang.org/x/sys/unix"
)

func TestCanceledResultOutput(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	var stdout, stderr bytes.Buffer
	code := run(ctx, []string{"--json", "version"}, &stdout, &stderr)
	jsonError(t, cliResult{code: code, out: stdout.String(), errOut: stderr.String()}, 1, "output_error")
}

func TestCLIProcessOutput(t *testing.T) {
	f := newCLIFixture(t)
	stop := f.startDaemon(t, "daemon")
	defer stop(syscall.SIGTERM)
	owner := strings.Repeat("a", 64)
	successJSON[tracking.Project](t, f, "project", "create", "--project-id", owner, "--name", "Project")

	t.Run("closed stdout", func(t *testing.T) {
		cmd := f.command(t, "--json", "task", "create", "--project-id", owner, "--title", "closed stdout")
		var stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = closedReaderPipe(t), &stderr
		code := startPipeCommand(t, cmd)()
		assertCommittedTask(t, f, owner, "closed stdout")
		jsonError(t, cliResult{code: code, errOut: stderr.String()}, 1, "output_error")
		if !strings.Contains(stderr.String(), "Check current state before retrying") {
			t.Fatalf("missing reconciliation guidance: %q", stderr.String())
		}
	})
	t.Run("closed stderr", func(t *testing.T) {
		cmd := f.command(t, "--json", "version", "extra")
		cmd.Stderr = closedReaderPipe(t)
		if code := startPipeCommand(t, cmd)(); code != 2 {
			t.Fatalf("closed diagnostic pipe changed exit status to %d", code)
		}
	})

	for _, tc := range []struct {
		name        string
		sig         os.Signal
		blockStderr bool
	}{
		{name: "blocked stdout interrupt", sig: os.Interrupt},
		{name: "blocked stdout termination", sig: syscall.SIGTERM},
		{name: "both streams blocked", sig: syscall.SIGTERM, blockStderr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			proxy, listener := f.withPeer(t, strings.ReplaceAll(tc.name, " ", "-"))
			replied := make(chan struct{})
			await := servePeer(t, listener, func(conn *net.UnixConn, req requestFrame) error {
				if req.Method != "task.create" {
					return fmt.Errorf("unexpected method: %s", req.Method)
				}
				frame, err := forwardFrame(f.run, req)
				if err != nil {
					return err
				}
				if err := replyFrame(conn, frame); err != nil {
					return err
				}
				// No signal is sent until the client has received the complete
				// reply and closed its transport connection.
				var extra [1]byte
				if n, err := conn.Read(extra[:]); n != 0 || !errors.Is(err, io.EOF) {
					return fmt.Errorf("waiting for client to consume reply: %d, %v", n, err)
				}
				close(replied)
				return nil
			})
			cmd := proxy.command(t, "--json", "task", "create", "--project-id", owner, "--title", tc.name, "--original-report", "private-result-marker")
			var stderr bytes.Buffer
			cmd.Stdout, cmd.Stderr = fullPipe(t), &stderr
			if tc.blockStderr {
				cmd.Stderr = fullPipe(t)
			}
			wait := startPipeCommand(t, cmd)
			select {
			case <-replied:
			case <-time.After(5 * time.Second):
				t.Fatal("client did not close the reply connection")
			}
			assertCommittedTask(t, f, owner, tc.name)
			if err := cmd.Process.Signal(tc.sig); err != nil {
				t.Fatal(err)
			}
			code := wait()
			if tc.blockStderr {
				if code != 1 {
					t.Fatalf("blocked diagnostic pipe changed exit status to %d", code)
				}
			} else {
				jsonError(t, cliResult{code: code, errOut: stderr.String()}, 1, "output_error")
				if !strings.Contains(stderr.String(), "Check current state before retrying") || strings.Contains(stderr.String(), "private-result-marker") {
					t.Fatalf("unexpected output failure diagnostic: %q", stderr.String())
				}
			}
			await()
			assertCommittedTask(t, f, owner, tc.name)
		})
	}
}

func assertCommittedTask(t *testing.T, f cliFixture, owner, title string) {
	t.Helper()
	page := successJSON[tracking.Page[tracking.Task]](t, f, "task", "list", "--project-id", owner)
	count := 0
	for _, item := range page.Items {
		if item.Title == title {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("committed record count for %q = %d, want 1", title, count)
	}
}

func closedReaderPipe(t *testing.T) *os.File {
	t.Helper()
	reader, writer := testPipe(t)
	if err := reader.Close(); err != nil {
		t.Fatal(err)
	}
	return writer
}

func fullPipe(t *testing.T) *os.File {
	t.Helper()
	_, writer := testPipe(t)
	fd := int(writer.Fd())
	if err := unix.SetNonblock(fd, true); err != nil {
		t.Fatal(err)
	}
	var filler [4096]byte
	for _, size := range []int{len(filler), 1} {
		for {
			_, err := unix.Write(fd, filler[:size])
			if errors.Is(err, unix.EAGAIN) {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := unix.SetNonblock(fd, false); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		flags, err := unix.FcntlInt(uintptr(fd), unix.F_GETFL, 0)
		if err != nil || flags&unix.O_NONBLOCK != 0 {
			t.Errorf("child changed shared pipe flags: flags=%#x, err=%v", flags, err)
		}
	})
	return writer
}

func testPipe(t *testing.T) (*os.File, *os.File) {
	t.Helper()
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reader.Close(); _ = writer.Close() })
	return reader, writer
}

func startPipeCommand(t *testing.T, cmd *exec.Cmd) func() int {
	t.Helper()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		done <- cmd.Wait()
		close(done)
	}()
	t.Cleanup(func() {
		select {
		case <-done:
		default:
			_ = cmd.Process.Kill()
			<-done
		}
	})
	return func() int {
		t.Helper()
		select {
		case err := <-done:
			if err == nil {
				return 0
			}
			var exit *exec.ExitError
			if !errors.As(err, &exit) {
				t.Fatal(err)
			}
			return exit.ExitCode()
		case <-time.After(2 * time.Second):
			t.Fatal("process did not exit while the pipe remained full")
			return -1
		}
	}
}
