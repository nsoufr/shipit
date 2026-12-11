// Package daemon owns the local store and exposes Shipit's Unix socket API.
package daemon

import (
	"context"
	"errors"
	"fmt"
	"log"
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
	// ServiceID identifies a launchd definition for the local readiness proof.
	ServiceID string
	// OnReady is called after execution recovery and protected socket setup.
	OnReady          func(context.Context) error
	nativeCodexPath  string
	nativeClaudePath string
	nativePTY        func() (*os.File, *os.File, error)
	BuildTransport   BuildTransport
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
	path, err := socketPath(cfg.RuntimeDir)
	if err != nil {
		return err
	}
	if !validPath(cfg.DataDir) {
		return ErrUnsafePath
	}
	dbPath := cfg.DataDir + "/" + dbName
	if atOrBelowReservedPath(cfg.RuntimeDir, dbPath) ||
		atOrBelowReservedPath(cfg.RuntimeDir, store.OwnershipLockPath(dbPath)) ||
		atOrBelowReservedPath(cfg.DataDir, path) ||
		atOrBelowReservedPath(cfg.DataDir, cfg.RuntimeDir+"/"+lockName) {
		return fmt.Errorf("%w: configured directory intersects a reserved file", ErrUnsafePath)
	}
	if err := ownedDirectory(cfg.RuntimeDir, true, true); err != nil {
		return fmt.Errorf("daemon runtime directory: %w", err)
	}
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
	resources := &Resources{local: local, dataDir: cfg.DataDir, configFile: cfg.ConfigFile}
	return serve(ctx, listener, resources, cfg, db)
}

func serve(ctx context.Context, listener *net.UnixListener, resources *Resources, cfg Config, db *store.Store) error {
	ctx, cancel := context.WithCancel(ctx)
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
	tad := tadWorker{local: resources.local, configFile: cfg.ConfigFile, startup: time.Now().UTC()}
	var worker investigator
	var buildWorker builder
	var baselineWorker qaBaselineWorker
	if cfg.ConfigFile != "" {
		runner, err := NewRunner(resources)
		if err != nil {
			return fmt.Errorf("prepare daemon investigation: %w", err)
		}
		worker = investigator{cfg: cfg, runner: runner, proofs: tracking.ReadDeliveryProof}
		if err := worker.reconcile(ctx); err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return fmt.Errorf("reconcile daemon investigation: %w", err)
		}
		buildWorker = builder{cfg: cfg, runner: runner, db: db, proofs: tracking.ReadDeliveryProof}
		if err := buildWorker.reconcile(ctx); err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return fmt.Errorf("reconcile daemon Build: %w", err)
		}
		tad.builder = buildWorker
		baselineWorker = qaBaselineWorker{builder: buildWorker}
		if err := baselineWorker.reconcile(ctx); err != nil && ctx.Err() == nil {
			return fmt.Errorf("reconcile daemon QA baseline: %w", err)
		}
	}
	resources.todoistAuth = newTodoistAuth(ctx, cfg, os.Getenv("SHIPIT_TODOIST_OAUTH_FIXTURE"))

	resources.todoist = todoist.NewBackend(db, resources.local, resources.todoistAuth.trackingClient, time.Now, func(owner project.ID) (tracking.FlowView, error) {
		return configuredFlow(cfg.ConfigFile, owner)
	})
	probes := &probeWorker{cfg: cfg, resources: resources, ctx: ctx, requests: &requests, active: make(map[tracking.RunID]context.CancelFunc)}
	if err := resources.local.RecoverProbes(ctx, probes.cleanup); err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return fmt.Errorf("reconcile deployment probes: %w", err)
	}
	if err := resources.local.RecoverDelivery(ctx); err != nil && ctx.Err() == nil {
		return fmt.Errorf("reconcile deployment observation: %w", err)
	}
	if err := tad.recover(ctx); err != nil && ctx.Err() == nil {
		return fmt.Errorf("reconcile TAD execution: %w", err)
	}
	if err := tad.sweep(ctx); err != nil && ctx.Err() == nil {
		log.Print("shipit: startup TAD recovery is pending")
	}
	requests.Go(func() { tad.loop(ctx) })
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
	if worker.runner != nil {
		requests.Go(func() { worker.loop(ctx) })
		autopilot := autopilotWorker{cfg, worker.runner}
		resources.phaseRuns = &phaseRuns{autopilot, ctx, &requests}
		requests.Go(func() { autopilot.loop(ctx) })
		requests.Go(func() { autopilot.loopScripts(ctx, localScriptHost) })
		requests.Go(func() { autopilot.loopWatchers(ctx, localScriptHost) })
		requests.Go(func() { buildWorker.loop(ctx) })
		requests.Go(func() { baselineWorker.loop(ctx) })
		delivery := deliveryWorker{cfg: cfg, local: resources.local}
		requests.Go(func() { delivery.loop(ctx) })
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
			defer func() { <-slots }()
			handle(ctx, conn, resources, cfg, nativeSlots, probes)
		})
	}
}
