package daemon

import (
	"compress/gzip"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/store"
	"github.com/contribyard/shipit/internal/tracking"
)

// startRetired starts the daemon on a stored database, stops it when it is
// ready and opens the database again.
func startRetired(t *testing.T, cfg Config) *store.Store {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	reached := errors.New("readiness observed")
	cfg.OnReady = func(context.Context) error { return reached }
	wantError(t, Run(ctx, cfg), reached)
	db, err := store.Open(filepath.Join(cfg.DataDir, dbName))
	check(t, err)
	t.Cleanup(func() { check(t, db.Close()) })
	return db
}

func TestStartupLeavesDamagedRetiredRecord(t *testing.T) {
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
	row, err := startRetired(t, cfg).Get(namespace, key)
	check(t, err)
	if string(row) != archived {
		t.Fatalf("startup changed the retired row: %q", row)
	}
}

// The daemon starts on databases of the retired workflow, including ones with
// a monitoring claim that was prepared or launched, and serves their tasks.
func TestStartupOnRetiredWorkflowDatabases(t *testing.T) {
	archives, err := filepath.Glob("../tracking/testdata/legacy-*.db.gz")
	check(t, err)
	if len(archives) != 8 {
		t.Fatalf("found %d retired databases", len(archives))
	}
	for _, archive := range archives {
		t.Run(filepath.Base(archive), func(t *testing.T) {
			cfg := layout(t)
			check(t, os.Mkdir(cfg.DataDir, 0700))
			file, err := os.Open(archive)
			check(t, err)
			defer file.Close()
			reader, err := gzip.NewReader(file)
			check(t, err)
			data, err := io.ReadAll(reader)
			check(t, err)
			check(t, os.WriteFile(filepath.Join(cfg.DataDir, dbName), data, 0600))
			local := tracking.NewLocal(startRetired(t, cfg), nil)
			projects, err := local.ListProjects(tracking.PageRequest{})
			check(t, err)
			for _, project := range projects.Items {
				tasks, err := local.ListTasks(project.ID, tracking.PageRequest{})
				check(t, err)
				if len(tasks.Items) == 0 {
					t.Fatal("the project lost its tasks")
				}
			}
		})
	}
}
