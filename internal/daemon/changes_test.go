package daemon

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/store"
	"github.com/contribyard/shipit/internal/tracking"
)

type changeFixture struct {
	client    Client
	db        *store.Store
	local     *tracking.Local
	resources *Resources
	stop      func() error
}

// serveChanges serves a real bbolt store whose change waits end after timeout.
func serveChanges(t *testing.T, timeout time.Duration) *changeFixture {
	t.Helper()
	cfg := layout(t)
	check(t, os.Mkdir(cfg.RuntimeDir, 0700))
	check(t, os.Mkdir(cfg.DataDir, 0700))
	db, err := store.Open(filepath.Join(cfg.DataDir, "store.db"))
	check(t, err)
	t.Cleanup(func() { check(t, db.Close()) })
	local := tracking.NewLocal(db, nil)
	resources, err := NewResources(local, cfg.DataDir)
	check(t, err)
	resources.changes = newChangeWaits(timeout)
	listener := fixtureListener(t, cfg, 0600)
	check(t, listener.SetDeadline(time.Time{}))
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- serve(ctx, listener, resources, cfg, db) }()
	f := &changeFixture{client: Client{RuntimeDir: cfg.RuntimeDir}, db: db, local: local, resources: resources}
	var result error
	stopped := false
	f.stop = func() error {
		if !stopped {
			stopped = true
			cancel()
			result = <-done
		}
		return result
	}
	t.Cleanup(func() { check(t, f.stop()) })
	return f
}

func (f *changeFixture) waiting(t *testing.T, n int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for len(f.resources.changes.slots) != n {
		if time.Now().After(deadline) {
			t.Fatalf("%d change waits, want %d", len(f.resources.changes.slots), n)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

type waitResult struct {
	mark tracking.ChangeMark
	err  error
}

func (f *changeFixture) wait(ctx context.Context, after *uint64) <-chan waitResult {
	result := make(chan waitResult, 1)
	go func() {
		mark, err := f.client.WaitForChange(ctx, projectOne, after)
		result <- waitResult{mark, err}
	}()
	return result
}

func TestChangeWaitWakesOnlyForTheProject(t *testing.T) {
	f := serveChanges(t, time.Minute)
	_, err := f.local.CreateProject(projectOne, tracking.ProjectDraft{Name: "Watched"})
	check(t, err)
	_, err = f.local.CreateProject(projectTwo, tracking.ProjectDraft{Name: "Other"})
	check(t, err)
	// Without a watermark the daemon replies at once with the current one.
	primed, err := f.client.WaitForChange(t.Context(), projectOne, nil)
	check(t, err)
	if primed != (tracking.ChangeMark{Watermark: 2}) {
		t.Fatalf("primed = %+v", primed)
	}
	result := f.wait(t.Context(), &primed.Watermark)
	f.waiting(t, 1)
	_, err = f.local.CreateTask(projectTwo, tracking.NewTask{Title: "Elsewhere", Priority: tracking.P1})
	check(t, err)
	select {
	case got := <-result:
		t.Fatalf("another project's change woke the wait: %+v", got)
	case <-time.After(100 * time.Millisecond):
	}
	_, err = f.local.CreateTask(projectOne, tracking.NewTask{Title: "Watched task", Priority: tracking.P1})
	check(t, err)
	got := <-result
	check(t, got.err)
	if got.mark != (tracking.ChangeMark{Watermark: 4, Changed: true}) {
		t.Fatalf("woken = %+v", got.mark)
	}
	f.waiting(t, 0)
	// An event the client has not seen yet replies without waiting.
	stale := uint64(3)
	if mark, err := f.client.WaitForChange(t.Context(), projectOne, &stale); err != nil || !mark.Changed {
		t.Fatalf("missed change = %+v %v", mark, err)
	}
	// Waiting writes nothing.
	head, err := f.local.EventWatermark()
	check(t, err)
	if head != 4 {
		t.Fatalf("waits appended events: head %d", head)
	}
}

func TestChangeWaitTimesOutWithTheCurrentWatermark(t *testing.T) {
	f := serveChanges(t, 400*time.Millisecond)
	_, err := f.local.CreateProject(projectTwo, tracking.ProjectDraft{Name: "Other"})
	check(t, err)
	zero := uint64(0)
	result := f.wait(t.Context(), &zero)
	got := <-result
	check(t, got.err)
	if got.mark != (tracking.ChangeMark{Watermark: 1}) {
		t.Fatalf("timeout reply = %+v", got.mark)
	}
	// Another project's commit during the wait advances the watermark the
	// timeout reports.
	result = f.wait(t.Context(), &got.mark.Watermark)
	f.waiting(t, 1)
	_, err = f.local.CreateTask(projectTwo, tracking.NewTask{Title: "Elsewhere", Priority: tracking.P1})
	check(t, err)
	if got = <-result; got.err != nil || got.mark != (tracking.ChangeMark{Watermark: 2}) {
		t.Fatalf("timeout after another project's change = %+v %v", got.mark, got.err)
	}
}

func TestChangeWaitLimitsAndCancellation(t *testing.T) {
	f := serveChanges(t, time.Minute)
	zero := uint64(0)
	ctx, cancel := context.WithCancel(t.Context())
	var results []<-chan waitResult
	for range maxChangeWaiters {
		results = append(results, f.wait(ctx, &zero))
	}
	f.waiting(t, maxChangeWaiters)
	if _, err := f.client.WaitForChange(t.Context(), projectOne, &zero); !errors.Is(err, ErrWaitLimit) {
		t.Fatalf("wait beyond the limit = %v", err)
	}
	// Held waits leave other calls served.
	if _, err := f.client.GetProject(t.Context(), projectOne); !errors.Is(err, tracking.ErrNotFound) {
		t.Fatalf("request while waits are held = %v", err)
	}
	// A client that goes away ends its wait.
	cancel()
	for _, result := range results {
		if got := <-result; got.err == nil {
			t.Fatalf("canceled wait = %+v", got.mark)
		}
	}
	f.waiting(t, 0)
	conn, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: filepath.Join(f.client.RuntimeDir, socketName), Net: "unix"})
	check(t, err)
	_, err = io.WriteString(conn, `{"version":1,"method":"project.changes.wait","params":{"project_id":"`+string(projectOne)+`","after":0}}`+"\n")
	check(t, err)
	f.waiting(t, 1)
	check(t, conn.Close())
	f.waiting(t, 0)
	// Shutdown ends the waits still held.
	result := f.wait(t.Context(), &zero)
	f.waiting(t, 1)
	stopped := make(chan error, 1)
	go func() { stopped <- f.stop() }()
	select {
	case err := <-stopped:
		check(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("a held wait delayed shutdown")
	}
	if got := <-result; got.err == nil {
		t.Fatalf("wait survived shutdown: %+v", got.mark)
	}
}

func TestChangeWaitRejectsInvalidRequests(t *testing.T) {
	f := serveChanges(t, time.Minute)
	if _, err := f.client.WaitForChange(t.Context(), "not-a-project", nil); !errors.Is(err, tracking.ErrInvalid) {
		t.Fatalf("invalid project = %v", err)
	}
	cfg := Config{RuntimeDir: f.client.RuntimeDir}
	for message, want := range map[string]string{
		`{"version":1,"method":"project.changes.wait","params":{"project_id":"x"}}`:                                    `"invalid_input"`,
		`{"version":1,"method":"project.changes.wait","params":{"project_id":"` + string(projectOne) + `","since":1}}`: `"invalid_request"`,
	} {
		reply := string(rawTracking(t, cfg, message+"\n"))
		if !strings.Contains(reply, want) {
			t.Fatalf("%s = %s", message, reply)
		}
	}
	// A closed store fails the read rather than waiting.
	check(t, f.db.Close())
	if _, err := f.client.WaitForChange(t.Context(), projectOne, nil); err == nil {
		t.Fatal("closed store watermark succeeded")
	}
	zero := uint64(0)
	if _, err := f.client.WaitForChange(t.Context(), projectOne, &zero); err == nil {
		t.Fatal("closed store wait succeeded")
	}
}

func TestChangeWaitClientChecksReplies(t *testing.T) {
	for _, tt := range []struct {
		name, body string
		after      *uint64
		want       error
	}{
		{"older daemon", `{"version":1,"error":"unknown_method"}`, nil, ErrUnknownMethod},
		{"wait limit", `{"version":1,"error":"wait_limit"}`, nil, ErrWaitLimit},
		{"primed change", `{"version":1,"result":{"watermark":3,"changed":true}}`, nil, ErrProtocol},
		{"unchanged behind", `{"version":1,"result":{"watermark":3,"changed":false}}`, ptr(uint64(4)), ErrProtocol},
		{"unchanged", `{"version":1,"result":{"watermark":4,"changed":false}}`, ptr(uint64(4)), nil},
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
					_, err = io.WriteString(conn, tt.body+"\n")
				}
				replied <- err
			}()
			_, err := (Client{RuntimeDir: cfg.RuntimeDir}).WaitForChange(t.Context(), projectOne, tt.after)
			if tt.want == nil {
				check(t, err)
			} else {
				wantError(t, err, tt.want)
			}
			check(t, <-replied)
		})
	}
}

func ptr[T any](v T) *T { return &v }
