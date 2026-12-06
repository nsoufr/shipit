package daemonsmoke

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/daemon"
	"github.com/contribyard/shipit/internal/store"
)

func TestDaemonProcess(t *testing.T) {
	args := os.Args
	if len(args) < 4 || args[len(args)-3] != "--" {
		return
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		_, _ = io.Copy(io.Discard, os.Stdin)
		cancel()
	}()
	if err := daemon.Run(ctx, daemon.Config{DataDir: args[len(args)-2], RuntimeDir: args[len(args)-1]}); err != nil {
		t.Fatal(err)
	}
}

type owner struct {
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	output  *bytes.Buffer
	stopped <-chan error
}

func process(t *testing.T, data, runtime string) owner {
	t.Helper()
	executable, err := os.Executable()
	check(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, executable, "-test.run=^TestDaemonProcess$", "--", data, runtime)
	output := &bytes.Buffer{}
	cmd.Stdout = output
	cmd.Stderr = output
	stdin, err := cmd.StdinPipe()
	check(t, err)
	check(t, cmd.Start())
	stopped := make(chan error, 1)
	go func() {
		stopped <- cmd.Wait()
		close(stopped)
	}()
	t.Cleanup(func() {
		cancel()
		<-stopped
	})
	return owner{cmd: cmd, stdin: stdin, output: output, stopped: stopped}
}

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func (p owner) wait(t *testing.T) error {
	t.Helper()
	select {
	case err := <-p.stopped:
		return err
	case <-time.After(4 * time.Second):
		t.Fatal("daemon child did not exit")
		return nil
	}
}

func (p owner) ready(t *testing.T, runtime string) {
	t.Helper()
	client := daemon.Client{RuntimeDir: runtime}
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case err := <-p.stopped:
			t.Fatalf("daemon child exited before readiness: %v\n%s", err, p.output)
		case <-ctx.Done():
			t.Fatal("daemon child did not become ready")
		case <-tick.C:
			h, err := client.Health(ctx)
			if err == nil {
				if h != (daemon.Health{Version: 1, Status: "ready"}) {
					t.Fatalf("health = %+v", h)
				}
				return
			}
		}
	}
}

func (p owner) rejects(t *testing.T, want error) {
	t.Helper()
	if err := p.wait(t); err == nil || !strings.Contains(p.output.String(), want.Error()) {
		t.Fatalf("child accepted a conflicting owner or failed differently: %v\n%s", err, p.output)
	}
}

func TestDaemonOwnershipSmoke(t *testing.T) {
	root, err := os.MkdirTemp("", "sds-")
	check(t, err)
	t.Cleanup(func() { check(t, os.RemoveAll(root)) })
	root, err = filepath.EvalSymlinks(root)
	check(t, err)
	data := filepath.Join(root, "data")
	runtime := filepath.Join(root, "run")
	dbPath := filepath.Join(data, "shipit.db")
	socketPath := filepath.Join(runtime, "shipit.sock")
	check(t, os.Mkdir(data, 0700))
	db, err := store.Open(dbPath)
	check(t, err)
	t.Cleanup(func() { check(t, db.Close()) })
	check(t, db.Write([]store.Change{{Namespace: "task", Key: "fixture", Value: []byte("queued")}},
		[]store.NewEvent{{Namespace: "task", Data: []byte("scheduled")}}))
	check(t, db.Close())

	first := process(t, data, runtime)
	first.ready(t, runtime)
	socketBefore, err := os.Lstat(socketPath)
	check(t, err)
	process(t, filepath.Join(root, "other-data"), runtime).rejects(t, daemon.ErrSocketInUse)
	process(t, data, filepath.Join(root, "other-run")).rejects(t, store.ErrLocked)
	socketAfter, err := os.Lstat(socketPath)
	check(t, err)
	if !os.SameFile(socketBefore, socketAfter) {
		t.Fatal("a competing daemon changed the live socket")
	}
	first.ready(t, runtime)
	check(t, first.cmd.Process.Kill())
	if err := first.wait(t); err == nil {
		t.Fatal("crash fixture exited successfully")
	}
	if _, err := os.Lstat(socketPath); err != nil {
		t.Fatal("abrupt child exit should leave a stale socket:", err)
	}
	client := daemon.Client{RuntimeDir: runtime}
	if _, err := client.Health(t.Context()); !errors.Is(err, daemon.ErrUnavailable) {
		t.Fatalf("stale socket health error = %v", err)
	}

	restarted := process(t, data, runtime)
	restarted.ready(t, runtime)
	check(t, restarted.stdin.Close())
	if err := restarted.wait(t); err != nil {
		t.Fatal(fmt.Errorf("restarted child failed graceful cancellation: %w\n%s", err, restarted.output))
	}
	if _, err := os.Lstat(socketPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("socket after graceful exit = %v", err)
	}
	reopened, err := store.Open(dbPath)
	check(t, err)
	defer reopened.Close()
	value, err := reopened.Get("task", "fixture")
	check(t, err)
	events, err := reopened.Events(0, 2)
	check(t, err)
	if string(value) != "queued" || len(events) != 1 || string(events[0].Data) != "scheduled" {
		t.Fatalf("daemon changed persisted fixtures: %q, %+v", value, events)
	}
	t.Log("independent processes proved Unix health, runtime and bbolt ownership, crash recovery, graceful cleanup and persistent records")
}
