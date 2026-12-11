package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/store"
	"github.com/contribyard/shipit/internal/tracking"
)

func TestStartupDoesNotReconcileHistoricalTAD(t *testing.T) {
	cfg := layout(t)
	check(t, os.Mkdir(cfg.DataDir, 0700))
	db, err := store.Open(filepath.Join(cfg.DataDir, dbName))
	check(t, err)
	local := tracking.NewLocal(db, nil)
	_, err = local.CreateProject(projectOne, tracking.ProjectDraft{Name: "Historical monitoring"})
	check(t, err)
	task, err := local.CreateTask(projectOne, tracking.NewTask{Title: "Historical deployment"})
	check(t, err)
	// A damaged pending execution must not become a missed, unsent window.
	const namespace = "tad.active_attempts"
	key := string(projectOne) + "/" + string(task.ID)
	archived := "invalid-run"
	check(t, db.Write([]store.Change{{Namespace: namespace, Key: key, Value: []byte(archived)}},
		[]store.NewEvent{{Namespace: "fixture"}}))
	check(t, db.Close())
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	reached := errors.New("readiness observed")
	cfg.OnReady = func(context.Context) error { return reached }
	wantError(t, Run(ctx, cfg), reached)
	db, err = store.Open(filepath.Join(cfg.DataDir, dbName))
	check(t, err)
	defer func() { check(t, db.Close()) }()
	row, err := db.Get(namespace, key)
	check(t, err)
	if string(row) != archived {
		t.Fatalf("startup changed historical TAD row: %q", row)
	}
}
