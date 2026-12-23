package daemon

import (
	"cmp"
	"context"
	"errors"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/tracking"
	"golang.org/x/sys/unix"
)

const (
	processMethod = "daemon.process"
	stopMethod    = "daemon.stop"
	logName       = "daemon.log"
	// maxListedRuns bounds the runs named in one reply. The counts are exact.
	maxListedRuns = 32

	StartAutomatic  = "automatic"
	StartForeground = "foreground"
)

// ErrStopPending reports a daemon that accepted a stop and had not released
// its runtime directory when the caller's wait ended.
var ErrStopPending = errors.New("daemon accepted the stop and is still shutting down")

// Start describes how this daemon process was started. The caller supplies it;
// the daemon only reports it.
type Start struct {
	// Version is the Shipit version of the executable.
	Version    string
	Executable string
	WorkingDir string
	// Automatic marks a daemon that bare shipit started detached from a shell.
	Automatic bool
	// LogFile receives the output of an automatically started daemon.
	LogFile string
}

// ActiveRun is a daemon run that has started and not yet settled.
type ActiveRun struct {
	ProjectID project.ID      `json:"project_id"`
	TaskID    tracking.TaskID `json:"task_id"`
	Phase     tracking.Phase  `json:"phase"`
	RunID     tracking.RunID  `json:"run_id"`
	// ManagedSession marks a run whose harness is an interactive session on
	// Shipit's tmux server.
	ManagedSession bool `json:"managed_session"`
}

// Process is the daemon's own account of itself. Runs lists at most
// maxListedRuns of the ActiveRuns.
type Process struct {
	PID             int         `json:"pid"`
	StartedAt       time.Time   `json:"started_at"`
	Version         string      `json:"shipit_version"`
	Executable      string      `json:"executable"`
	WorkingDir      string      `json:"working_dir"`
	Start           string      `json:"start"`
	ConfigDir       string      `json:"config_dir"`
	DataDir         string      `json:"data_dir"`
	RuntimeDir      string      `json:"runtime_dir"`
	LogFile         string      `json:"log_file"`
	ActiveRuns      int         `json:"active_runs"`
	ManagedSessions int         `json:"managed_sessions"`
	Runs            []ActiveRun `json:"runs"`
}

// StopReceipt answers a stop request. A daemon that refuses names its runs.
type StopReceipt struct {
	Stopping   bool        `json:"stopping"`
	PID        int         `json:"pid"`
	ActiveRuns int         `json:"active_runs"`
	Runs       []ActiveRun `json:"runs"`
}

type stopRequest struct {
	Force bool `json:"force"`
}

// plainText reports text that a terminal shows as it is: valid UTF-8 without
// control or formatting characters.
func plainText(text string) bool {
	return utf8.ValidString(text) && strings.IndexFunc(text, func(r rune) bool { return !unicode.IsPrint(r) }) < 0
}

func validActivity(active, sessions int, runs []ActiveRun) bool {
	return active >= len(runs) && sessions >= 0 && sessions <= active && len(runs) <= maxListedRuns &&
		(len(runs) == active || len(runs) == maxListedRuns) &&
		!slices.ContainsFunc(runs, func(run ActiveRun) bool {
			return !run.ProjectID.Valid() || !run.RunID.Valid() || run.TaskID != "" && !run.TaskID.Valid() ||
				run.Phase == "" || !plainText(string(run.Phase))
		})
}

// validProcess reports a reply with the shape a daemon gives for runtimeDir.
// A directory name may hold any character but NUL, so the paths are checked
// as paths and it is the reader's task to show them safely.
func validProcess(p Process, runtimeDir string) bool {
	absolute := func(path string) bool { return filepath.IsAbs(path) && !strings.ContainsRune(path, 0) }
	known := func(path string) bool { return path == "" || absolute(path) }
	return p.PID > 0 && !p.StartedAt.IsZero() && p.RuntimeDir == runtimeDir && plainText(p.Version) &&
		absolute(p.DataDir) && known(p.ConfigDir) && known(p.Executable) && known(p.WorkingDir) &&
		(p.Start == StartAutomatic && p.LogFile == LogFile(p.DataDir) || p.Start == StartForeground && p.LogFile == "") &&
		validActivity(p.ActiveRuns, p.ManagedSessions, p.Runs)
}

// Process asks the daemon that answers on the runtime socket to describe itself.
func (c Client) Process(ctx context.Context) (Process, error) {
	return callTracking(ctx, c, processMethod, struct{}{}, func(p Process) bool { return validProcess(p, c.RuntimeDir) }, false)
}

// Stop asks the daemon that answers on the runtime socket to shut down. A
// daemon with runs in progress refuses unless force is set, and the receipt
// names them. After an accepted stop, Stop waits up to wait for the daemon to
// close the connection, which it does after releasing its runtime lock, and
// then until the socket is gone and the runtime lock is free. It signals no
// process.
func (c Client) Stop(ctx context.Context, force bool, wait time.Duration) (StopReceipt, error) {
	if err := ctx.Err(); err != nil {
		return StopReceipt{}, err
	}
	frame, _ := trackingRequest(stopMethod, stopRequest{Force: force})
	conn, err := c.dialTracking(ctx)
	if err != nil {
		return StopReceipt{}, err
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	_ = conn.SetDeadline(time.Now().Add(ioTimeout))
	receipt, err := exchangeTracking(ctx, conn, frame, stopMethod, func(r StopReceipt) bool {
		return r.PID > 0 && validActivity(r.ActiveRuns, 0, r.Runs) && (r.Stopping || !force && r.ActiveRuns > 0)
	}, false)
	if err != nil || !receipt.Stopping {
		return receipt, err
	}
	deadline := time.Now().Add(wait)
	_ = conn.SetDeadline(deadline)
	// Nothing follows the receipt: the read ends when the daemon closes
	// the connection or the wait is over.
	if _, err = conn.Read(make([]byte, 1)); errors.Is(err, os.ErrDeadlineExceeded) {
		return receipt, ErrStopPending
	}
	// The daemon unlinks its socket, closes its store and only then
	// releases the lock. The connection can end before that: a concurrent
	// interrupt or second stop closes it early. The free lock is what says
	// the daemon is gone.
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		_, err := os.Lstat(c.RuntimeDir + "/" + socketName)
		if held, lockErr := c.RuntimeHeld(); errors.Is(err, fs.ErrNotExist) && lockErr == nil && !held {
			return receipt, nil
		}
		if !time.Now().Before(deadline) {
			return receipt, ErrStopPending
		}
		select {
		case <-ctx.Done():
			return receipt, ctx.Err()
		case <-tick.C:
		}
	}
}

// activeRuns is the daemon's in-memory account of the runs it is executing.
// The zero value is ready.
type activeRuns struct {
	mu   sync.Mutex
	runs map[tracking.RunID]ActiveRun
}

// begin records a run until the returned function is called.
func (a *activeRuns) begin(run tracking.Run) func() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.runs == nil {
		a.runs = make(map[tracking.RunID]ActiveRun)
	}
	a.runs[run.ID] = ActiveRun{ProjectID: run.ProjectID, TaskID: run.TaskID, Phase: run.Phase, RunID: run.ID}
	return func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		delete(a.runs, run.ID)
	}
}

// session marks an active run as an interactive managed session.
func (a *activeRuns) session(id tracking.RunID) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if run, found := a.runs[id]; found {
		run.ManagedSession = true
		a.runs[id] = run
	}
}

// snapshot returns the exact counts and the first runs by ID.
func (a *activeRuns) snapshot() (active, sessions int, listed []ActiveRun) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, run := range a.runs {
		listed = append(listed, run)
		if run.ManagedSession {
			sessions++
		}
	}
	slices.SortFunc(listed, func(a, b ActiveRun) int { return cmp.Compare(a.RunID, b.RunID) })
	return len(listed), sessions, listed[:min(len(listed), maxListedRuns)]
}

// shutdownControl lets a stop request end serving and learn when the
// runtime lock has been released.
type shutdownControl struct {
	mu      sync.Mutex
	cancel  context.CancelFunc
	waiting []io.Closer
}

func (s *shutdownControl) arm(cancel context.CancelFunc) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cancel = cancel
}

// stop keeps the requester's connection open until release and ends serving.
func (s *shutdownControl) stop(requester io.Closer) {
	s.mu.Lock()
	s.waiting = append(s.waiting, requester)
	cancel := s.cancel
	s.mu.Unlock()
	cancel()
}

// release closes the connections of the stop requests. Run calls it after
// the store is closed, the socket removed and the runtime lock released.
func (s *shutdownControl) release() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, requester := range s.waiting {
		_ = requester.Close()
	}
	s.waiting = nil
}

func (m *Resources) describeProcess(cfg Config) Process {
	active, sessions, runs := m.active.snapshot()
	p := Process{PID: os.Getpid(), StartedAt: m.started, Version: cfg.Start.Version, Executable: cfg.Start.Executable,
		WorkingDir: cfg.Start.WorkingDir, Start: StartForeground, DataDir: cfg.DataDir, RuntimeDir: cfg.RuntimeDir,
		LogFile: cfg.Start.LogFile, ActiveRuns: active, ManagedSessions: sessions, Runs: runs}
	if cfg.Start.Automatic {
		p.Start = StartAutomatic
	}
	if cfg.ConfigFile != "" {
		p.ConfigDir = filepath.Dir(cfg.ConfigFile)
	}
	return p
}

// serveProcess answers the two requests about the daemon process itself. It
// reports whether the connection is now held for a stopping daemon.
func serveProcess(ctx context.Context, conn *net.UnixConn, resources *Resources, cfg Config, r request, detach func() bool) bool {
	reply := response{Version: protocolVersion}
	if r.Method == processMethod {
		reply.Result, reply.Error = track(ctx, r.Params, func(struct{}) (Process, error) {
			return resources.describeProcess(cfg), nil
		})
		_ = writeTrackingReply(conn, reply, maxTrackingResponse)
		return false
	}
	var receipt StopReceipt
	reply.Result, reply.Error = track(ctx, r.Params, func(p stopRequest) (StopReceipt, error) {
		active, _, runs := resources.active.snapshot()
		receipt = StopReceipt{Stopping: p.Force || active == 0, PID: os.Getpid(), ActiveRuns: active, Runs: runs}
		return receipt, nil
	})
	if writeTrackingReply(conn, reply, maxTrackingResponse) != nil || !receipt.Stopping {
		return false
	}
	// Serving ends from here. The connection stays open until the runtime
	// lock is released, so its end tells the requester the daemon is gone.
	detach()
	resources.control.stop(conn)
	return true
}

// LogFile is the log of an automatically started daemon for a data directory.
func LogFile(dataDir string) string {
	return dataDir + "/" + logName
}

// OpenLog checks the directories as Run does, creates a missing data
// directory under the same rules and opens the private, append-only log of an
// automatically started daemon. It returns the file and its path.
func OpenLog(cfg Config) (*os.File, string, error) {
	if _, _, err := checkLayout(cfg); err != nil {
		return nil, "", err
	}
	if err := ownedDirectory(cfg.DataDir, true, false); err != nil {
		return nil, "", err
	}
	path := LogFile(cfg.DataDir)
	// Without O_NONBLOCK the open of a FIFO waits for a reader. A FIFO
	// without one answers ENXIO, and one with a reader fails the check below.
	fd, err := unix.Open(path, unix.O_WRONLY|unix.O_APPEND|unix.O_CREAT|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0600)
	switch {
	case errors.Is(err, unix.ELOOP), errors.Is(err, unix.EISDIR), errors.Is(err, unix.ENXIO):
		return nil, "", errors.Join(ErrUnsafePath, err)
	case err != nil:
		return nil, "", err
	}
	// The daemon inherits this open file as its output: leave it blocking.
	_ = unix.SetNonblock(fd, false)
	file := os.NewFile(uintptr(fd), path)
	if err := privateLog(file); err != nil {
		return nil, "", errors.Join(err, file.Close())
	}
	return file, path, nil
}

func privateLog(file *os.File) error {
	info, err := file.Stat()
	switch {
	case err != nil:
		return err
	case !info.Mode().IsRegular() || !owned(info) || info.Mode().Perm()&0077 != 0 || info.Sys().(*syscall.Stat_t).Nlink != 1:
		return ErrUnsafePath
	}
	return nil
}
