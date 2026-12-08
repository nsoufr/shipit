package daemon

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/store"
)

func TestTADStartupRejectsCorruptPendingOwnership(t *testing.T) {
	f, task, _ := setupTADDaemon(t, `{"harness":"codex","model":"fixture-tad-exact"}`)
	db, err := store.Open(filepath.Join(f.cfg.DataDir, dbName))
	check(t, err)
	// A damaged pending execution must not become a missed, unsent window.
	check(t, db.Write([]store.Change{{Namespace: "tad.active_attempts",
		Key: string(f.owner) + "/" + string(task.ID), Value: []byte("invalid-run")}}, []store.NewEvent{{Namespace: "fixture"}}))
	check(t, db.Close())
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	err = Run(ctx, f.cfg)
	if err == nil || !strings.Contains(err.Error(), "reconcile TAD execution") {
		t.Fatalf("startup served without knowing whether the pending run had stopped: %v", err)
	}
}
