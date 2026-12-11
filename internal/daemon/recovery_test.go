package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
	"github.com/contribyard/shipit/internal/tracking"
)

func TestStartupRecoveryPrecedesReadiness(t *testing.T) {
	for _, corrupt := range []bool{false, true} {
		name := "commits before readiness callback"
		if corrupt {
			name = "corruption prevents readiness"
		}
		t.Run(name, func(t *testing.T) {
			cfg := layout(t)
			check(t, os.Mkdir(cfg.DataDir, 0700))
			path := filepath.Join(cfg.DataDir, dbName)
			settings, err := config.Load(filepath.Join(t.TempDir(), "absent.json"))
			check(t, err)
			db, err := store.Open(path)
			check(t, err)
			defer db.Close()
			now := func() time.Time { return time.Date(2026, 7, 6, 0, 0, 0, 0, time.UTC) }
			local := tracking.NewLocal(db, now)
			owner := project.ID(strings.Repeat("a", 64))
			_, err = local.CreateProject(owner, tracking.ProjectDraft{Name: "example"})
			check(t, err)
			_, err = local.EnableProjectExecution(owner, 0, "operator")
			check(t, err)
			task, err := local.CreateTask(owner, tracking.NewTask{Title: "example"})
			check(t, err)
			claim, err := local.Reservations(settings).Reserve(owner, task.ID, task.Revision)
			check(t, err)
			if corrupt {
				run, err := local.BindRun(owner, claim.ID, claim.Revision)
				check(t, err)
				_, grant, err := local.RecordLaunchIntent(owner, run.ID, run.Revision, nil)
				check(t, err)
				if !grant {
					t.Fatal("fixture did not record intent")
				}
				check(t, db.Write([]store.Change{{
					Namespace: "execution.runs.claims." + string(owner), Key: string(claim.ID), Delete: true,
				}}, []store.NewEvent{{Namespace: "recovery.fixture"}}))
			}
			check(t, db.Close())

			rejected := errors.New("readiness notification rejected by fixture")
			called := false
			cfg.OnReady = func(context.Context) error {
				called = true
				return rejected
			}
			err = Run(t.Context(), cfg)
			switch {
			case corrupt:
				wantError(t, err, store.ErrCorrupt)
				if !strings.Contains(err.Error(), "reconcile daemon execution claims") || called {
					t.Fatalf("corrupt startup: readiness called = %t, error = %v", called, err)
				}
			default:
				wantError(t, err, rejected)
				if !called {
					t.Fatal("readiness callback was not called")
				}
			}
			_, err = os.Lstat(filepath.Join(cfg.RuntimeDir, socketName))
			wantError(t, err, os.ErrNotExist)
			db, err = store.Open(path)
			check(t, err)
			defer db.Close()
			local = tracking.NewLocal(db, now)
			receipt, err := local.GetRecoveryReceipt(owner, claim.ID)
			if corrupt {
				wantError(t, err, tracking.ErrNotFound)
				active, err := local.Reservations(settings).ActiveForTask(owner, task.ID)
				check(t, err)
				if active != claim {
					t.Fatalf("corrupt startup changed active claim: %+v", active)
				}
			} else {
				check(t, err)
				if receipt.Disposition != tracking.RecoveryNoLaunch {
					t.Fatalf("recovery did not commit before readiness failure: %+v", receipt)
				}
			}
		})
	}
}

type cancelOnRecoveryContext struct {
	context.Context
	cancel context.CancelFunc
	checks int
}

func (ctx *cancelOnRecoveryContext) Err() error {
	ctx.checks++
	if ctx.checks == 2 {
		ctx.cancel()
	}
	return ctx.Context.Err()
}

func TestStartupRecoveryCancellation(t *testing.T) {
	cfg := layout(t)
	base, cancel := context.WithCancel(t.Context())
	defer cancel()
	ctx := &cancelOnRecoveryContext{Context: base, cancel: cancel}
	cfg.OnReady = func(context.Context) error {
		t.Fatal("canceled recovery reported readiness")
		return nil
	}
	check(t, Run(ctx, cfg))
	wantError(t, ctx.Context.Err(), context.Canceled)
	_, err := os.Lstat(filepath.Join(cfg.RuntimeDir, socketName))
	wantError(t, err, os.ErrNotExist)
}

func TestStartupRejectsUnsafeFlowRunnerArtifactStorage(t *testing.T) {
	cfg := layout(t)
	cfg.ConfigFile = filepath.Join(filepath.Dir(cfg.DataDir), "config.json")
	check(t, os.Mkdir(cfg.DataDir, 0700))
	source := t.TempDir()
	check(t, os.Symlink(source, filepath.Join(cfg.DataDir, "artifacts")))
	cfg.OnReady = func(context.Context) error {
		t.Fatal("readiness advertised before verifying flow artifact storage")
		return nil
	}
	err := Run(t.Context(), cfg)
	wantError(t, err, tracking.ErrUnsafeArtifact)
	if !strings.Contains(err.Error(), "prepare flow runner") {
		t.Fatalf("unsafe artifacts did not fail flow-runner setup: %v", err)
	}
	_, err = os.Lstat(filepath.Join(cfg.RuntimeDir, socketName))
	wantError(t, err, os.ErrNotExist)
}
