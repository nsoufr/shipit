// Package daemon owns the local store and exposes Shipit's Unix socket API.
package daemon

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"sync"
	"time"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
	"github.com/contribyard/shipit/internal/tracking"
	"github.com/contribyard/shipit/internal/tracking/todoist"
)

const (
	dbName     = "shipit.db"
	maxClients = 16
	ioTimeout  = 2 * time.Second
)

// Config separates persistent data from the runtime socket and ownership lock.
// Both directory paths must be absolute and clean.
type Config struct {
	DataDir    string
	RuntimeDir string
	// ConfigFile is the configuration used by the daemon-enabled CLI.
	ConfigFile string
	// Start is how the process was started, for the daemon's own report.
	Start Start
	// OnReady is called after execution recovery and protected socket setup.
	OnReady          func(context.Context) error
	nativeCodexPath  string
	nativeClaudePath string
	nativePTY        func() (*os.File, *os.File, error)
}

// Run owns the store until ctx is canceled or the listener fails. Cancellation
// closes the listener and interrupts active connections before releasing ownership.
func Run(ctx context.Context, cfg Config) error {
	return run(ctx, cfg, net.ListenUnix)
}

func run(ctx context.Context, cfg Config, listen func(string, *net.UnixAddr) (*net.UnixListener, error)) (err error) {
	if ctx.Err() != nil {
		return nil
	}
	path, dbPath, err := checkLayout(cfg)
	if err != nil {
		return err
	}
	if err := ownedDirectory(cfg.RuntimeDir, true, true); err != nil {
		return fmt.Errorf("daemon runtime directory: %w", err)
	}
	// Registered before the lock so that it runs after the lock's release:
	// a stop request's connection ends once the runtime directory is free.
	control := &shutdownControl{}
	defer control.release()
	lock, err := lockRuntime(cfg.RuntimeDir)
	if err != nil {
		return fmt.Errorf("daemon runtime lock: %w", err)
	}
	defer func() { err = errors.Join(err, releaseRuntimeLock(lock)) }()

	if err := ownedDirectory(cfg.DataDir, true, false); err != nil {
		return fmt.Errorf("daemon data directory: %w", err)
	}
	db, err := store.Open(dbPath)
	if err != nil {
		return fmt.Errorf("open daemon store: %w", err)
	}
	defer func() { err = errors.Join(err, db.Close()) }()

	if err := stopOrphanedInteractiveSessions(cfg.RuntimeDir); err != nil {
		return fmt.Errorf("stop interrupted interactive sessions: %w", err)
	}
	local := tracking.NewLocal(db, nil)
	if err := local.RecoverInterruptedExecutions(ctx); err != nil {
		if ctx.Err() != nil && errors.Is(err, ctx.Err()) {
			return nil
		}
		return fmt.Errorf("reconcile daemon execution claims: %w", err)
	}

	if err := reclaimSocket(ctx, path); err != nil {
		return fmt.Errorf("prepare daemon socket: %w", err)
	}
	listener, err := listen("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return fmt.Errorf("listen on daemon socket: %w", err)
	}
	cleanup, err := activateSocket(path, listener)
	defer func() { err = errors.Join(err, cleanup()) }()
	if err != nil {
		return fmt.Errorf("activate daemon socket: %w", err)
	}
	resources := &Resources{local: local, dataDir: cfg.DataDir, configFile: cfg.ConfigFile, control: control}
	return serve(ctx, listener, resources, cfg, db)
}

// checkLayout validates the configured directories before anything is
// created and returns the socket and database paths.
func checkLayout(cfg Config) (socket, database string, err error) {
	socket, err = socketPath(cfg.RuntimeDir)
	if err != nil {
		return "", "", err
	}
	if !validPath(cfg.DataDir) {
		return "", "", ErrUnsafePath
	}
	database = cfg.DataDir + "/" + dbName
	if atOrBelowReservedPath(cfg.RuntimeDir, database) ||
		atOrBelowReservedPath(cfg.RuntimeDir, store.OwnershipLockPath(database)) ||
		atOrBelowReservedPath(cfg.DataDir, socket) ||
		atOrBelowReservedPath(cfg.DataDir, cfg.RuntimeDir+"/"+lockName) {
		return "", "", fmt.Errorf("%w: configured directory intersects a reserved file", ErrUnsafePath)
	}
	return socket, database, nil
}

func serve(ctx context.Context, listener *net.UnixListener, resources *Resources, cfg Config, db *store.Store) error {
	ctx, cancel := context.WithCancel(ctx)
	if resources.control == nil {
		resources.control = &shutdownControl{}
	}
	resources.control.arm(cancel)
	resources.started = time.Now()
	var requests sync.WaitGroup
	stop := context.AfterFunc(ctx, func() { _ = listener.Close() })
	defer func() {
		cancel()
		stop()
		requests.Wait()
		if resources.todoistAuth != nil {
			resources.todoistAuth.workers.Wait()
		}
	}()
	var runner *Runner
	if cfg.ConfigFile != "" {
		var err error
		runner, err = NewRunner(resources)
		if err != nil {
			return fmt.Errorf("prepare flow runner: %w", err)
		}
		resources.phaseRuns = &phaseRuns{autopilotWorker{cfg, runner}, ctx, &requests, make(chan scriptRestartRequest), make(chan watcherRunRequest)}
	}
	if resources.changes == nil {
		resources.changes = newChangeWaits(changeWaitTimeout)
	}
	if resources.dispatch == nil {
		resources.dispatch = newDispatchSessions(resources.local, cfg)
	}
	resources.todoistAuth = newTodoistAuth(ctx, cfg, os.Getenv("SHIPIT_TODOIST_OAUTH_FIXTURE"))

	resources.todoist = todoist.NewBackend(db, resources.local, resources.todoistAuth.trackingClient, time.Now, func(owner project.ID) (tracking.FlowView, error) {
		return configuredFlow(cfg.ConfigFile, owner)
	})
	if cfg.OnReady != nil {
		if ctx.Err() != nil {
			return nil
		}
		if err := cfg.OnReady(ctx); err != nil {
			return err
		}
	}
	requests.Go(func() { loopTodoist(ctx, resources.todoist) })
	requests.Go(func() { loopFlows(ctx, resources.local, 15*time.Second) })
	requests.Go(func() { loopDailyReports(ctx, resources.local, 15*time.Second, cfg.ConfigFile) })
	requests.Go(func() { loopDispatchSessions(ctx, resources.dispatch, dispatchWatchInterval) })
	if runner != nil {
		autopilot := resources.phaseRuns.worker
		requests.Go(func() { autopilot.loop(ctx) })
		requests.Go(func() { autopilot.loopScripts(ctx, localScriptHost, resources.phaseRuns.restarts) })
		requests.Go(func() { autopilot.loopWatchers(ctx, localScriptHost, resources.phaseRuns.watcherRuns) })
	}
	slots := make(chan struct{}, maxClients)
	nativeSlots := make(chan struct{}, maxNativeClients)
	for {
		select {
		case <-ctx.Done():
			return nil
		case slots <- struct{}{}:
		}
		conn, err := listener.AcceptUnix()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return fmt.Errorf("accept daemon connection: %w", err)
		}
		requests.Go(func() {
			var once sync.Once
			release := func() { once.Do(func() { <-slots }) }
			defer release()
			handle(ctx, conn, resources, cfg, nativeSlots, release)
		})
	}
}
