package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/store"
	"github.com/contribyard/shipit/internal/tracking"
)

func TestProbeHistoryReadsRetainedRuns(t *testing.T) {
	f := newResourceFixture(t)
	run := tracking.ProbeRun{
		ProjectID: f.owner, ID: tracking.RunID("run_" + strings.Repeat("a", 32)),
		Route: config.Route{Harness: config.Codex, Model: "history-fixture"}, Commit: f.commit,
		CreatedAt: workflowTime, UpdatedAt: workflowTime, State: tracking.ProbeFailed, Reason: "Synthetic archived failure.",
	}
	row, err := json.Marshal(run)
	resourceOK(t, err)
	const heads = "deployment.probe.heads"
	const runs = "deployment.probe.runs."
	head := fmt.Appendf(nil, `{"latest":%q,"active":false,"version":0}`, run.ID)
	resourceOK(t, f.db.Write([]store.Change{
		{Namespace: heads, Key: string(f.owner), Value: head},
		{Namespace: runs + string(f.owner), Key: string(run.ID), Value: row},
	}, []store.NewEvent{{Namespace: "fixture"}}))
	client := serveNativeFixture(t, f, Config{})
	for _, id := range []tracking.RunID{"", run.ID} {
		got, err := client.GetProbeHistory(t.Context(), f.owner, id)
		resourceOK(t, err)
		if got.ID != run.ID || got.State != run.State || got.Reason != run.Reason {
			t.Fatalf("historical receipt differs: %+v", got)
		}
	}
	_, err = client.GetProbeHistory(t.Context(), f.owner, "bad")
	resourceError(t, err, tracking.ErrInvalid)
	_, err = client.GetProbeHistory(t.Context(), f.owner, tracking.RunID("run_"+strings.Repeat("b", 32)))
	resourceError(t, err, tracking.ErrNotFound)
	archived, err := f.db.Get(runs+string(f.owner), string(run.ID))
	resourceOK(t, err)
	if string(archived) != string(row) {
		t.Fatal("read-only probe history changed the archived run")
	}
}

func TestDaemonStartupLeavesRetiredProbeRecordsAlone(t *testing.T) {
	cfg := layout(t)
	resourceOK(t, os.Mkdir(cfg.DataDir, 0700))
	db, err := store.Open(filepath.Join(cfg.DataDir, dbName))
	resourceOK(t, err)
	key := strings.Repeat("a", 64)
	resourceOK(t, db.Write([]store.Change{{Namespace: "deployment.probe.heads", Key: key, Value: []byte("bad")}},
		[]store.NewEvent{{Namespace: "fixture", Data: []byte("corrupt probe journal")}}))
	resourceOK(t, db.Close())
	reached := errors.New("readiness observed")
	cfg.OnReady = func(context.Context) error { return reached }
	resourceError(t, Run(t.Context(), cfg), reached)
	db, err = store.Open(filepath.Join(cfg.DataDir, dbName))
	resourceOK(t, err)
	defer db.Close()
	raw, err := db.Get("deployment.probe.heads", key)
	resourceOK(t, err)
	if string(raw) != "bad" {
		t.Fatalf("startup rewrote the retired probe row: %q", raw)
	}
}
