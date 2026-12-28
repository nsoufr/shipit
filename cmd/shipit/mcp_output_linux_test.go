package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/tracking"
	"golang.org/x/sys/unix"
)

// heldPipe is a pipe nobody reads, filled until it takes free more bytes
// and no more: the standard output of a server whose harness stopped
// reading. The pipe holds whole pages, so free is a multiple of one.
func heldPipe(t *testing.T, free int) (reader, writer *os.File, filled int) {
	t.Helper()
	reader, writer = testPipe(t)
	fd := int(writer.Fd())
	sessionOK(t, unix.SetNonblock(fd, true))
	var filler [4096]byte
	for {
		n, err := unix.Write(fd, filler[:])
		if errors.Is(err, unix.EAGAIN) {
			break
		}
		sessionOK(t, err)
		filled += n
	}
	sessionOK(t, unix.SetNonblock(fd, false))
	if free%len(filler) != 0 || filled%len(filler) != 0 {
		t.Fatalf("the pipe took %d bytes and is asked to free %d: not whole pages", filled, free)
	}
	_, err := io.ReadFull(reader, make([]byte, free))
	sessionOK(t, err)
	return reader, writer, filled - free
}

// A server whose harness does not read its answers still ends with a
// signal and with its input, with the documented exit codes, and leaves
// nothing on its output but the start of the one line it was writing.
func TestMCPEndsWhileItsOutputIsNotReadCLI(t *testing.T) {
	f := newCLIFixture(t)
	owner, task := strings.Repeat("a", 64), tracking.TaskID(strings.Repeat("1", 32))
	const list = `{"jsonrpc":"2.0","id":1,"method":"tools/list"}` + "\n"
	// The line the server answers with, from a server that is read.
	probe := f.command(t, mcpArgs("session", owner, task, "fixture")...)
	probe.Stdin = strings.NewReader(list)
	answered := runCommand(t, probe)
	answer := answered.out
	if answered.code != 0 || len(answer) <= 4096 || !json.Valid([]byte(answer)) || strings.Count(answer, "\n") != 1 {
		t.Fatalf("the list of tools is no single line longer than a page: %+v", answered)
	}
	for _, tc := range []struct {
		name   string
		signal syscall.Signal
		code   int
		stderr string
	}{
		{"SIGINT", syscall.SIGINT, 130, "shipit: The command was interrupted.\n"},
		{"SIGTERM", syscall.SIGTERM, 130, "shipit: The command was interrupted.\n"},
		{"input closed", 0, 0, ""},
	} {
		// With no room the server writes nothing; with one page it writes
		// the first page of its line and waits for the reader.
		for _, free := range []int{0, 4096} {
			t.Run(fmt.Sprintf("%s with %d bytes of room", tc.name, free), func(t *testing.T) {
				reader, writer, filled := heldPipe(t, free)
				input, requests := testPipe(t)
				cmd := f.command(t, mcpArgs("session", owner, task, "fixture")...)
				var stderr bytes.Buffer
				cmd.Stdin, cmd.Stdout, cmd.Stderr = input, writer, &stderr
				sessionOK(t, cmd.Start())
				exited := make(chan error, 1)
				go func() { exited <- cmd.Wait() }()
				t.Cleanup(func() {
					select {
					case <-exited:
					default:
						_ = cmd.Process.Kill()
						<-exited
					}
				})
				// Three requests: the first answer cannot be written whole.
				// The server took them and wrote what the pipe had room for.
				_, err := io.WriteString(requests, list+list+list)
				sessionOK(t, err)
				for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
					unread, err := unix.IoctlGetInt(int(requests.Fd()), unix.TIOCINQ)
					sessionOK(t, err)
					written, err := unix.IoctlGetInt(int(reader.Fd()), unix.TIOCINQ)
					sessionOK(t, err)
					if unread == 0 && written == filled+free {
						break
					}
					if time.Now().After(deadline) {
						t.Fatalf("the server left %d bytes of its requests unread and the pipe at %d bytes", unread, written)
					}
				}
				time.Sleep(200 * time.Millisecond)
				started := time.Now()
				if tc.signal != 0 {
					sessionOK(t, cmd.Process.Signal(tc.signal))
				} else {
					sessionOK(t, requests.Close())
				}
				select {
				case err := <-exited:
					exited <- err
					var exit *exec.ExitError
					if err != nil && !errors.As(err, &exit) {
						t.Fatal(err)
					}
				case <-time.After(6 * time.Second):
					t.Fatalf("the server is still running 6s after %s, stderr %q", tc.name, stderr.String())
				}
				if code := cmd.ProcessState.ExitCode(); code != tc.code || stderr.String() != tc.stderr {
					t.Errorf("exit %d after %v, stderr %q", code, time.Since(started), stderr.String())
				}
				// The server left the pipe as its harness made it: blocking.
				if flags, err := unix.FcntlInt(writer.Fd(), unix.F_GETFL, 0); err != nil || flags&unix.O_NONBLOCK != 0 {
					t.Errorf("the server changed the flags of its output: %#x, %v", flags, err)
				}
				sessionOK(t, writer.Close())
				left, err := io.ReadAll(reader)
				sessionOK(t, err)
				if len(left) != filled+free || bytes.ContainsFunc(left[:filled], func(r rune) bool { return r != 0 }) || string(left[filled:]) != answer[:free] {
					t.Errorf("the output holds %d bytes after the %d that filled it: %.300q, want the first %d bytes of the answer", len(left)-filled, filled, left[filled:], free)
				}
			})
		}
	}
}
