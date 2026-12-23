package daemon

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/store"
	"github.com/contribyard/shipit/internal/tracking"
)

func processRun(n int) tracking.Run {
	return tracking.Run{ID: tracking.RunID(fmt.Sprintf("run_%032x", n)), ProjectID: projectOne,
		TaskID: tracking.TaskID(fmt.Sprintf("%032x", n)), Phase: "build"}
}

func TestTask75ProcessDescribesTheDaemonThatAnswers(t *testing.T) {
	cfg := layout(t)
	cfg.ConfigFile = filepath.Join(filepath.Dir(cfg.DataDir), "config", "config.json")
	cfg.Start = Start{Version: "9.9.9", Executable: "/opt/shipit", WorkingDir: "/work/tree", Automatic: true, LogFile: cfg.DataDir + "/daemon.log"}
	before := time.Now()
	cancel, result := start(t, cfg)
	defer func() { cancel(); stopped(t, result) }()
	client := Client{RuntimeDir: cfg.RuntimeDir}
	got, err := client.Process(t.Context())
	check(t, err)
	if got.StartedAt.Before(before) || got.StartedAt.After(time.Now()) {
		t.Fatalf("start time %v is outside the test", got.StartedAt)
	}
	got.StartedAt = time.Time{}
	want := Process{PID: os.Getpid(), Version: "9.9.9", Executable: "/opt/shipit", WorkingDir: "/work/tree", Start: StartAutomatic,
		ConfigDir: filepath.Dir(cfg.ConfigFile), DataDir: cfg.DataDir, RuntimeDir: cfg.RuntimeDir, LogFile: cfg.DataDir + "/daemon.log"}
	if fmt.Sprintf("%+v", got) != fmt.Sprintf("%+v", want) {
		t.Fatalf("process = %+v, want %+v", got, want)
	}
	// Health keeps its own contract beside the new method.
	health, err := client.Health(t.Context())
	if err != nil || health != (Health{Version: 1, Status: "ready"}) {
		t.Fatalf("health = %+v, %v", health, err)
	}
	for request, want := range map[string]string{
		`{"version":1,"method":"daemon.process"}`:                                  `{"version":1,"error":"invalid_request"}`,
		`{"version":1,"method":"daemon.process","params":null}`:                    `{"version":1,"error":"invalid_request"}`,
		`{"version":1,"method":"daemon.process","params":{"force":true}}`:          `{"version":1,"error":"invalid_request"}`,
		`{"version":1,"method":"daemon.stop","params":{"force":null}}`:             `{"version":1,"error":"invalid_request"}`,
		`{"version":1,"method":"daemon.stop","params":{},"credential":"agent"}`:    `{"version":1,"error":"flow_credential_denied"}`,
		`{"version":1,"method":"daemon.process","params":{},"credential":"agent"}`: `{"version":1,"error":"flow_credential_denied"}`,
		`{"version":2,"method":"daemon.stop","params":{"force":true}}`:             `{"version":1,"error":"unsupported_version"}`,
	} {
		if reply := rawTracking(t, cfg, request+"\n"); string(reply) != want+"\n" {
			t.Errorf("%s answered %s, want %s", request, reply, want)
		}
	}
	if _, err := client.Health(t.Context()); err != nil {
		t.Fatalf("a refused request stopped the daemon: %v", err)
	}
}

func TestTask75ForegroundProcessWithoutConfiguration(t *testing.T) {
	cfg := layout(t)
	cancel, result := start(t, cfg)
	defer func() { cancel(); stopped(t, result) }()
	got, err := (Client{RuntimeDir: cfg.RuntimeDir}).Process(t.Context())
	check(t, err)
	if got.Start != StartForeground || got.ConfigDir != "" || got.LogFile != "" || got.ActiveRuns != 0 || got.ManagedSessions != 0 || got.Runs != nil {
		t.Fatalf("foreground process = %+v", got)
	}
}

func TestTask75StopEndsServingAndReleasesTheRuntime(t *testing.T) {
	cfg := layout(t)
	_, result := start(t, cfg)
	client := Client{RuntimeDir: cfg.RuntimeDir}
	receipt, err := client.Stop(t.Context(), false, 5*time.Second)
	check(t, err)
	if !receipt.Stopping || receipt.PID != os.Getpid() || receipt.ActiveRuns != 0 || receipt.Runs != nil {
		t.Fatalf("stop receipt = %+v", receipt)
	}
	// Stop returns only after the lock and the socket are released: a
	// successor can own the runtime directory at once.
	lock, err := lockRuntime(cfg.RuntimeDir)
	check(t, err)
	check(t, releaseRuntimeLock(lock))
	_, err = os.Lstat(filepath.Join(cfg.RuntimeDir, socketName))
	wantError(t, err, os.ErrNotExist)
	stopped(t, result)
	db, err := store.Open(filepath.Join(cfg.DataDir, dbName))
	check(t, err)
	check(t, db.Close())
	_, err = client.Process(t.Context())
	wantError(t, err, ErrUnavailable)
	_, err = client.Stop(t.Context(), false, time.Second)
	wantError(t, err, ErrUnavailable)
	cancel, result := start(t, cfg)
	cancel()
	stopped(t, result)
}

// serveProcessFixture serves a real store with runs already in progress. Like
// Run, it releases the stop requests after serving ends.
func serveProcessFixture(t *testing.T, runs ...tracking.Run) (Client, *Resources, <-chan error) {
	t.Helper()
	cfg := layout(t)
	check(t, os.Mkdir(cfg.RuntimeDir, 0700))
	check(t, os.Mkdir(cfg.DataDir, 0700))
	db, err := store.Open(filepath.Join(cfg.DataDir, "store.db"))
	check(t, err)
	t.Cleanup(func() { check(t, db.Close()) })
	resources, err := NewResources(tracking.NewLocal(db, nil), cfg.DataDir)
	check(t, err)
	resources.control = &shutdownControl{}
	for _, run := range runs {
		resources.active.begin(run)
	}
	listener := fixtureListener(t, cfg, 0600)
	check(t, listener.SetDeadline(time.Time{}))
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	done := make(chan error, 1)
	go func() {
		err := serve(ctx, listener, resources, cfg, db)
		resources.control.release()
		done <- err
	}()
	return Client{RuntimeDir: cfg.RuntimeDir}, resources, done
}

func TestTask75StopRefusesWhileRunsAreInProgressUnlessForced(t *testing.T) {
	first, second := processRun(1), processRun(2)
	client, resources, done := serveProcessFixture(t, second, first)
	resources.active.session(second.ID)
	process, err := client.Process(t.Context())
	check(t, err)
	want := []ActiveRun{
		{ProjectID: projectOne, TaskID: first.TaskID, Phase: "build", RunID: first.ID},
		{ProjectID: projectOne, TaskID: second.TaskID, Phase: "build", RunID: second.ID, ManagedSession: true},
	}
	if process.ActiveRuns != 2 || process.ManagedSessions != 1 || fmt.Sprint(process.Runs) != fmt.Sprint(want) {
		t.Fatalf("process activity = %+v", process)
	}
	receipt, err := client.Stop(t.Context(), false, time.Second)
	check(t, err)
	if receipt.Stopping || receipt.PID != os.Getpid() || receipt.ActiveRuns != 2 || fmt.Sprint(receipt.Runs) != fmt.Sprint(want) {
		t.Fatalf("refusal = %+v", receipt)
	}
	if _, err := client.Health(t.Context()); err != nil {
		t.Fatalf("the refused daemon stopped serving: %v", err)
	}
	select {
	case err := <-done:
		t.Fatalf("the refused daemon ended: %v", err)
	default:
	}
	receipt, err = client.Stop(t.Context(), true, 5*time.Second)
	check(t, err)
	if !receipt.Stopping || receipt.ActiveRuns != 2 || len(receipt.Runs) != 2 {
		t.Fatalf("forced stop = %+v", receipt)
	}
	check(t, <-done)
}

func TestTask75ActiveRunsAreCountedExactlyAndListedInOrder(t *testing.T) {
	var active activeRuns
	if n, sessions, listed := active.snapshot(); n != 0 || sessions != 0 || listed != nil {
		t.Fatalf("empty account = %d, %d, %v", n, sessions, listed)
	}
	active.session(processRun(1).ID)
	var ends []func()
	for n := maxListedRuns + 8; n > 0; n-- {
		ends = append(ends, active.begin(processRun(n)))
	}
	active.session(processRun(3).ID)
	active.session(processRun(maxListedRuns + 5).ID)
	n, sessions, listed := active.snapshot()
	if n != maxListedRuns+8 || sessions != 2 || len(listed) != maxListedRuns || listed[0].RunID != processRun(1).ID ||
		!listed[2].ManagedSession || listed[1].ManagedSession || listed[maxListedRuns-1].RunID != processRun(maxListedRuns).ID {
		t.Fatalf("account = %d, %d, %+v", n, sessions, listed)
	}
	for _, end := range ends {
		end()
	}
	if n, sessions, listed := active.snapshot(); n != 0 || sessions != 0 || len(listed) != 0 {
		t.Fatalf("ended account = %d, %d, %v", n, sessions, listed)
	}
}

// processPeer answers one request on a private socket and then does after.
func processPeer(t *testing.T, reply string, after func(*net.UnixConn, *net.UnixListener)) (Client, func()) {
	t.Helper()
	cfg := layout(t)
	check(t, os.Mkdir(cfg.RuntimeDir, 0700))
	listener := fixtureListener(t, cfg, 0600)
	done := make(chan error, 1)
	go func() {
		conn, err := listener.AcceptUnix()
		if err == nil {
			defer conn.Close()
			_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
			if _, err = bufio.NewReader(conn).ReadString('\n'); err == nil {
				_, err = io.WriteString(conn, strings.ReplaceAll(reply, "RUNTIME", cfg.RuntimeDir))
			}
			if err == nil && after != nil {
				after(conn, listener)
			}
		}
		done <- err
	}()
	return Client{RuntimeDir: cfg.RuntimeDir}, func() {
		t.Helper()
		check(t, <-done)
	}
}

func TestTask75ClientRejectsInvalidProcessReplies(t *testing.T) {
	valid := `{"pid":7,"started_at":"2026-12-23T10:00:00Z","shipit_version":"1.0.0","executable":"/bin/shipit","working_dir":"/",` +
		`"start":"foreground","config_dir":"/c","data_dir":"/d","runtime_dir":"RUNTIME","log_file":"","active_runs":0,"managed_sessions":0,"runs":null}`
	run := `{"project_id":"` + string(projectOne) + `","task_id":"","phase":"build","run_id":"` + string(processRun(1).ID) + `","managed_session":false}`
	client, finish := processPeer(t, `{"version":1,"result":`+valid+"}\n", nil)
	got, err := client.Process(t.Context())
	finish()
	if err != nil || got.PID != 7 || got.Version != "1.0.0" {
		t.Fatalf("valid reply = %+v, %v", got, err)
	}
	for name, change := range map[string][2]string{
		"no pid":                {`"pid":7`, `"pid":0`},
		"no start time":         {`"2026-12-23T10:00:00Z"`, `"0001-01-01T00:00:00Z"`},
		"unknown start":         {`"start":"foreground"`, `"start":"service"`},
		"another runtime":       {`RUNTIME`, `/elsewhere`},
		"more listed than runs": {`"runs":null`, `"runs":[` + run + `]`},
		"unlisted runs":         {`"active_runs":0`, `"active_runs":1`},
		"more sessions":         {`"managed_sessions":0`, `"managed_sessions":1`},
		"negative sessions":     {`"managed_sessions":0`, `"managed_sessions":-1`},
		"invalid run":           {`"active_runs":0,"managed_sessions":0,"runs":null`, `"active_runs":1,"managed_sessions":0,"runs":[` + strings.Replace(run, "run_", "bad_", 1) + `]`},
		"invalid project":       {`"active_runs":0,"managed_sessions":0,"runs":null`, `"active_runs":1,"managed_sessions":0,"runs":[` + strings.Replace(run, string(projectOne), "p", 1) + `]`},
		"unknown member":        {`"pid":7`, `"pid":7,"identity":"x"`},
	} {
		client, finish := processPeer(t, `{"version":1,"result":`+strings.Replace(valid, change[0], change[1], 1)+"}\n", nil)
		got, err := client.Process(t.Context())
		finish()
		if !errors.Is(err, ErrProtocol) || got.PID != 0 {
			t.Errorf("%s: accepted %+v, %v", name, got, err)
		}
	}
	client, finish = processPeer(t, `{"version":1,"result":`+strings.Replace(valid, `"active_runs":0,"managed_sessions":0,"runs":null`,
		`"active_runs":1,"managed_sessions":1,"runs":[`+run+`]`, 1)+"}\n", nil)
	got, err = client.Process(t.Context())
	finish()
	if err != nil || got.ActiveRuns != 1 || len(got.Runs) != 1 {
		t.Fatalf("reply with a run = %+v, %v", got, err)
	}
}

func TestTask75StopWaitsForTheDaemonToBeGone(t *testing.T) {
	accepted := `{"version":1,"result":{"stopping":true,"pid":7,"active_runs":0,"runs":null}}` + "\n"
	run := `{"project_id":"` + string(projectOne) + `","task_id":"","phase":"build","run_id":"` + string(processRun(1).ID) + `","managed_session":false}`
	hold := make(chan struct{})
	gone := func(conn *net.UnixConn, listener *net.UnixListener) {
		check(t, os.Remove(listener.Addr().String()))
	}
	for _, tc := range []struct {
		name  string
		reply string
		force bool
		wait  time.Duration
		after func(*net.UnixConn, *net.UnixListener)
		want  error
	}{
		{name: "closed and gone", reply: accepted, wait: 3 * time.Second, after: gone},
		{name: "still open at the limit", reply: accepted, wait: 30 * time.Millisecond, after: func(*net.UnixConn, *net.UnixListener) { <-hold }, want: ErrStopPending},
		{name: "closed with the socket left", reply: accepted, wait: 60 * time.Millisecond, want: ErrStopPending},
		{name: "refusal without runs", reply: `{"version":1,"result":{"stopping":false,"pid":7,"active_runs":0,"runs":null}}` + "\n", wait: time.Second, want: ErrProtocol},
		{name: "refusal of a forced stop", reply: `{"version":1,"result":{"stopping":false,"pid":7,"active_runs":1,"runs":[` + run + `]}}` + "\n", force: true, wait: time.Second, want: ErrProtocol},
		{name: "no process", reply: `{"version":1,"result":{"stopping":true,"pid":0,"active_runs":0,"runs":null}}` + "\n", wait: time.Second, want: ErrProtocol},
		{name: "unknown method", reply: `{"version":1,"error":"unknown_method"}` + "\n", wait: time.Second, want: ErrUnknownMethod},
		{name: "no reply", reply: "", wait: time.Second, want: ErrUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, finish := processPeer(t, tc.reply, tc.after)
			receipt, err := client.Stop(t.Context(), tc.force, tc.wait)
			if tc.name == "still open at the limit" {
				hold <- struct{}{}
			}
			finish()
			if tc.want == nil {
				if err != nil || !receipt.Stopping || receipt.PID != 7 {
					t.Fatalf("stop = %+v, %v", receipt, err)
				}
				return
			}
			wantError(t, err, tc.want)
		})
	}
	refused, finish := processPeer(t, `{"version":1,"result":{"stopping":false,"pid":7,"active_runs":1,"runs":[`+run+`]}}`+"\n", nil)
	receipt, err := refused.Stop(t.Context(), false, time.Second)
	finish()
	if err != nil || receipt.Stopping || len(receipt.Runs) != 1 || receipt.Runs[0].RunID != processRun(1).ID {
		t.Fatalf("refusal = %+v, %v", receipt, err)
	}
}

func TestTask75StopEndsWithItsCaller(t *testing.T) {
	accepted := `{"version":1,"result":{"stopping":true,"pid":7,"active_runs":0,"runs":null}}` + "\n"
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := (Client{RuntimeDir: layout(t).RuntimeDir}).Stop(canceled, false, time.Second)
	wantError(t, err, context.Canceled)

	// Canceled while the daemon still holds the connection.
	release := make(chan struct{})
	ctx, cancel := context.WithCancel(t.Context())
	client, finish := processPeer(t, accepted, func(*net.UnixConn, *net.UnixListener) { cancel(); <-release })
	_, err = client.Stop(ctx, false, 3*time.Second)
	wantError(t, err, context.Canceled)
	close(release)
	finish()

	// Canceled after the connection ended, while the socket is still there.
	ctx, cancel = context.WithCancel(t.Context())
	closed := make(chan struct{})
	client, finish = processPeer(t, accepted, func(conn *net.UnixConn, _ *net.UnixListener) {
		check(t, conn.Close())
		close(closed)
	})
	go func() { <-closed; time.Sleep(30 * time.Millisecond); cancel() }()
	_, err = client.Stop(ctx, false, 3*time.Second)
	wantError(t, err, context.Canceled)
	finish()
}

func TestTask75OpenLogCreatesAPrivateAppendOnlyFile(t *testing.T) {
	cfg := layout(t)
	file, path, err := OpenLog(cfg)
	check(t, err)
	if path != cfg.DataDir+"/daemon.log" {
		t.Fatalf("log path = %s", path)
	}
	_, err = io.WriteString(file, "first\n")
	check(t, err)
	check(t, file.Close())
	for name, mode := range map[string]os.FileMode{cfg.DataDir: 0700, path: 0600} {
		info, err := os.Lstat(name)
		check(t, err)
		if info.Mode().Perm() != mode {
			t.Fatalf("%s mode = %v", name, info.Mode())
		}
	}
	if _, err := os.Lstat(cfg.RuntimeDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("opening the log created the runtime directory: %v", err)
	}
	file, _, err = OpenLog(cfg)
	check(t, err)
	_, err = io.WriteString(file, "second\n")
	check(t, err)
	check(t, file.Close())
	raw, err := os.ReadFile(path)
	check(t, err)
	if string(raw) != "first\nsecond\n" {
		t.Fatalf("log = %q", raw)
	}
	// The daemon accepts the directory and the log the starter prepared.
	cancel, result := start(t, cfg)
	cancel()
	stopped(t, result)
}

func TestTask75OpenLogRefusesUnsafeFilesAndLayouts(t *testing.T) {
	for name, prepare := range map[string]func(Config, string){
		"symlink":   func(_ Config, path string) { check(t, os.Symlink("/dev/null", path)) },
		"directory": func(_ Config, path string) { check(t, os.Mkdir(path, 0700)) },
		"readable":  func(_ Config, path string) { check(t, os.WriteFile(path, nil, 0644)) },
		"second link": func(cfg Config, path string) {
			check(t, os.WriteFile(path, nil, 0600))
			check(t, os.Link(path, cfg.DataDir+"/alias"))
		},
		"shared parent": func(cfg Config, _ string) { check(t, os.Chmod(cfg.DataDir, 0770)) },
	} {
		cfg := layout(t)
		check(t, os.Mkdir(cfg.DataDir, 0700))
		prepare(cfg, cfg.DataDir+"/daemon.log")
		file, path, err := OpenLog(cfg)
		if !errors.Is(err, ErrUnsafePath) || file != nil || path != "" {
			t.Errorf("%s: OpenLog = %v, %q, %v", name, file, path, err)
		}
	}
	cfg := layout(t)
	check(t, os.Mkdir(cfg.DataDir, 0500))
	t.Cleanup(func() { _ = os.Chmod(cfg.DataDir, 0700) })
	_, _, err := OpenLog(cfg)
	resourceError(t, err, os.ErrPermission)

	for _, cfg := range []Config{
		{DataDir: "relative", RuntimeDir: "/tmp/run"},
		{DataDir: "/tmp/data", RuntimeDir: "relative"},
		{DataDir: "/tmp/shared/shipit.sock", RuntimeDir: "/tmp/shared"},
	} {
		if _, _, err := OpenLog(cfg); !errors.Is(err, ErrUnsafePath) {
			t.Errorf("OpenLog(%+v) = %v", cfg, err)
		}
	}
	closed, err := os.CreateTemp(t.TempDir(), "log")
	check(t, err)
	check(t, closed.Close())
	if err := privateLog(closed); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("closed log = %v", err)
	}
}

// holdRuntime takes the runtime lock as a daemon does and returns its release.
func holdRuntime(t *testing.T, dir string) func() {
	t.Helper()
	lock, err := lockRuntime(dir)
	check(t, err)
	released := false
	release := func() {
		if !released {
			released = true
			check(t, releaseRuntimeLock(lock))
		}
	}
	t.Cleanup(release)
	return release
}

// A stopping daemon whose requester connection ended early, as a concurrent
// cancellation can end it, is gone only when its runtime lock is free.
func TestTask75StopWaitsForTheRuntimeLock(t *testing.T) {
	accepted := `{"version":1,"result":{"stopping":true,"pid":7,"active_runs":0,"runs":null}}` + "\n"
	var release func()
	early := func(conn *net.UnixConn, listener *net.UnixListener) {
		release = holdRuntime(t, filepath.Dir(listener.Addr().String()))
		check(t, os.Remove(listener.Addr().String()))
		check(t, conn.Close())
	}
	client, finish := processPeer(t, accepted, early)
	_, err := client.Stop(t.Context(), false, 80*time.Millisecond)
	finish()
	wantError(t, err, ErrStopPending)
	release()

	client, finish = processPeer(t, accepted, early)
	type outcome struct {
		receipt StopReceipt
		err     error
	}
	stopping := make(chan outcome, 1)
	go func() {
		receipt, err := client.Stop(t.Context(), false, 5*time.Second)
		stopping <- outcome{receipt, err}
	}()
	finish()
	select {
	case got := <-stopping:
		t.Fatalf("stop returned %+v while the runtime lock was held", got)
	case <-time.After(100 * time.Millisecond):
	}
	release()
	if got := <-stopping; got.err != nil || !got.receipt.Stopping {
		t.Fatalf("stop after the release = %+v", got)
	}
}

func TestTask75OpenLogRefusesAFIFOPromptly(t *testing.T) {
	cfg := layout(t)
	check(t, os.Mkdir(cfg.DataDir, 0700))
	path := cfg.DataDir + "/daemon.log"
	check(t, syscall.Mkfifo(path, 0600))
	opened := make(chan error, 1)
	go func() {
		file, _, err := OpenLog(cfg)
		if file != nil {
			_ = file.Close()
		}
		opened <- err
	}()
	refused := func() {
		t.Helper()
		select {
		case err := <-opened:
			wantError(t, err, ErrUnsafePath)
		case <-time.After(3 * time.Second):
			// Let the blocked open end before the test does.
			reader, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
			check(t, err)
			<-opened
			check(t, reader.Close())
			t.Fatal("OpenLog waited for a reader of the FIFO")
		}
	}
	refused()
	// With a reader the FIFO opens at once and is still not a log.
	reader, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	check(t, err)
	defer reader.Close()
	go func() {
		file, _, err := OpenLog(cfg)
		if file != nil {
			_ = file.Close()
		}
		opened <- err
	}()
	refused()
}

func TestTask75ClientRejectsMisshapenProcessReplies(t *testing.T) {
	valid := `{"pid":7,"started_at":"2026-12-23T10:00:00Z","shipit_version":"1.0.0","executable":"/bin/shipit","working_dir":"/",` +
		`"start":"foreground","config_dir":"/c","data_dir":"/d","runtime_dir":"RUNTIME","log_file":"","active_runs":0,"managed_sessions":0,"runs":null}`
	run := `"active_runs":1,"managed_sessions":0,"runs":[{"project_id":"` + string(projectOne) + `","task_id":"","phase":"build","run_id":"` + string(processRun(1).ID) + `","managed_session":false}]`
	idle := `"active_runs":0,"managed_sessions":0,"runs":null`
	for name, change := range map[string][2]string{
		"relative executable":         {`"/bin/shipit"`, `"shipit"`},
		"relative working directory":  {`"working_dir":"/"`, `"working_dir":"work"`},
		"relative configuration":      {`"/c"`, `"c"`},
		"relative data directory":     {`"/d"`, `"d"`},
		"no data directory":           {`"/d"`, `""`},
		"NUL in a path":               {`"/bin/shipit"`, `"/bin/ship\u0000it"`},
		"log of a foreground daemon":  {`"log_file":""`, `"log_file":"/d/daemon.log"`},
		"automatic without its log":   {`"start":"foreground"`, `"start":"automatic"`},
		"another log":                 {`"start":"foreground","config_dir":"/c","data_dir":"/d","runtime_dir":"RUNTIME","log_file":""`, `"start":"automatic","config_dir":"/c","data_dir":"/d","runtime_dir":"RUNTIME","log_file":"/elsewhere/daemon.log"`},
		"run with an invalid phase":   {idle, strings.Replace(run, `"phase":"build"`, `"phase":"a\nb"`, 1)},
		"run with an invalid task":    {idle, strings.Replace(run, `"task_id":""`, `"task_id":"\u001b[2K"`, 1)},
		"run without a phase":         {idle, strings.Replace(run, `"phase":"build"`, `"phase":""`, 1)},
		"version with a line break":   {`"1.0.0"`, `"1.0.0\nforged"`},
		"version with an escape code": {`"1.0.0"`, `"\u001b[2K"`},
	} {
		client, finish := processPeer(t, `{"version":1,"result":`+strings.Replace(valid, change[0], change[1], 1)+"}\n", nil)
		got, err := client.Process(t.Context())
		finish()
		if !errors.Is(err, ErrProtocol) || got.PID != 0 {
			t.Errorf("%s: accepted %+v, %v", name, got, err)
		}
	}
	// What a daemon legitimately reports stays accepted: a directory name
	// may hold any character but NUL, and the unknown facts are empty.
	for name, change := range map[string][2]string{
		"control characters in a directory": {`"working_dir":"/"`, `"working_dir":"/x\u001b[2K\rforged\n"`},
		"unknown executable and directory":  {`"executable":"/bin/shipit","working_dir":"/"`, `"executable":"","working_dir":""`},
		"no configuration":                  {`"/c"`, `""`},
		"automatic with its log":            {`"start":"foreground","config_dir":"/c","data_dir":"/d","runtime_dir":"RUNTIME","log_file":""`, `"start":"automatic","config_dir":"/","data_dir":"/d","runtime_dir":"RUNTIME","log_file":"/d/daemon.log"`},
		"run with a task":                   {idle, strings.Replace(run, `"task_id":""`, `"task_id":"`+string(processRun(1).TaskID)+`"`, 1)},
	} {
		client, finish := processPeer(t, `{"version":1,"result":`+strings.Replace(valid, change[0], change[1], 1)+"}\n", nil)
		got, err := client.Process(t.Context())
		finish()
		if err != nil || got.PID != 7 {
			t.Errorf("%s: refused %+v, %v", name, got, err)
		}
	}
}

func TestTask75RuntimeHeldFollowsTheSingleInstanceLock(t *testing.T) {
	cfg := layout(t)
	client := Client{RuntimeDir: cfg.RuntimeDir}
	free := func(when string) {
		t.Helper()
		if held, err := client.RuntimeHeld(); err != nil || held {
			t.Fatalf("%s: held %t, %v", when, held, err)
		}
	}
	// The question creates nothing.
	free("no runtime directory")
	_, err := os.Lstat(cfg.RuntimeDir)
	wantError(t, err, os.ErrNotExist)
	check(t, os.Mkdir(cfg.RuntimeDir, 0700))
	free("no lock file")
	_, err = os.Lstat(cfg.RuntimeDir + "/" + lockName)
	wantError(t, err, os.ErrNotExist)

	release := holdRuntime(t, cfg.RuntimeDir)
	for range 2 {
		if held, err := client.RuntimeHeld(); err != nil || !held {
			t.Fatalf("held runtime: held %t, %v", held, err)
		}
	}
	release()
	free("released lock")
	// The question left the lock for a daemon to take.
	holdRuntime(t, cfg.RuntimeDir)()

	// A running daemon holds it until it has gone.
	cancel, result := start(t, cfg)
	if held, err := client.RuntimeHeld(); err != nil || !held {
		t.Fatalf("running daemon: held %t, %v", held, err)
	}
	if _, err := client.Health(t.Context()); err != nil {
		t.Fatalf("the question disturbed the daemon: %v", err)
	}
	cancel()
	stopped(t, result)
	free("stopped daemon")

	for name, prepare := range map[string]func(string){
		"symlink":   func(path string) { check(t, os.Symlink("/dev/null", path)) },
		"directory": func(path string) { check(t, os.Mkdir(path, 0700)) },
		"readable":  func(path string) { check(t, os.WriteFile(path, nil, 0644)) },
		"fifo":      func(path string) { check(t, syscall.Mkfifo(path, 0600)) },
	} {
		cfg := layout(t)
		check(t, os.Mkdir(cfg.RuntimeDir, 0700))
		prepare(cfg.RuntimeDir + "/" + lockName)
		if held, err := (Client{RuntimeDir: cfg.RuntimeDir}).RuntimeHeld(); !errors.Is(err, ErrUnsafePath) || held {
			t.Errorf("%s as the lock: held %t, %v", name, held, err)
		}
	}
	if held, err := (Client{RuntimeDir: "relative"}).RuntimeHeld(); !errors.Is(err, ErrUnsafePath) || held {
		t.Fatalf("relative runtime directory: held %t, %v", held, err)
	}
}

// A client's look at the lock is not another daemon: the daemon asks again,
// and still gives up a runtime that another daemon keeps.
func TestTask75RuntimeLockOutlastsAClientsLook(t *testing.T) {
	cfg := layout(t)
	check(t, os.Mkdir(cfg.RuntimeDir, 0700))
	look, err := os.OpenFile(cfg.RuntimeDir+"/"+lockName, os.O_RDONLY|os.O_CREATE, 0600)
	check(t, err)
	defer look.Close()
	check(t, syscall.Flock(int(look.Fd()), syscall.LOCK_SH|syscall.LOCK_NB))
	pause := lockProbePause
	t.Cleanup(func() { lockProbePause = pause })
	pauses := 0
	lockProbePause = func() {
		if pauses++; pauses == 2 {
			check(t, syscall.Flock(int(look.Fd()), syscall.LOCK_UN))
		}
	}
	lock, err := lockRuntime(cfg.RuntimeDir)
	check(t, err)
	if pauses != 2 {
		t.Fatalf("the daemon asked for the lock %d more times", pauses)
	}

	// The lock is exclusive as before, after the bounded retries.
	pauses = 0
	second, err := lockRuntime(cfg.RuntimeDir)
	if !errors.Is(err, ErrSocketInUse) || second != nil || pauses != lockProbeRetries {
		t.Fatalf("second daemon: %v, %v after %d pauses", second, err, pauses)
	}
	check(t, releaseRuntimeLock(lock))
}
