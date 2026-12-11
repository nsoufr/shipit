package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/store"
	"github.com/contribyard/shipit/internal/tracking/todoist"
)

func TestTodoistCredentialOwnershipAndFixtureIsolation(t *testing.T) {
	dir := t.TempDir()
	configFile := filepath.Join(dir, "config.json")
	credential := filepath.Join(dir, "todoist.token")
	fixture := filepath.Join(dir, "todoist-fixture.token")
	origin := "http://127.0.0.1:7000"
	rejected := func(path, endpoint string) {
		t.Helper()
		if got, err := todoistClient(path, endpoint); got != nil || !errors.Is(err, todoist.ErrCredential) {
			t.Fatalf("unsafe credential accepted: %v", err)
		}
	}
	rejected("relative/config.json", "")
	rejected(configFile, "")
	if err := os.WriteFile(credential, []byte("fixture-secret-with-newline\n"), 0640); err != nil {
		t.Fatal(err)
	}
	rejected(configFile, "")
	if err := os.Chmod(credential, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := todoistClient(configFile, ""); err != nil {
		t.Fatalf("private regular credential rejected: %v", err)
	}
	rejected(configFile, origin)
	if os.Geteuid() != 0 {
		if err := os.Chmod(dir, 0100); err != nil {
			t.Fatal(err)
		}
		rejected(configFile, "")
		if err := os.Chmod(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(credential, fixture); err != nil {
		t.Fatal(err)
	}
	rejected(configFile, origin)
	if err := os.Remove(fixture); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fixture, []byte(strings.Repeat("a", 4097)), 0600); err != nil {
		t.Fatal(err)
	}
	rejected(configFile, origin)
	if err := os.WriteFile(fixture, []byte("bad token"), 0600); err != nil {
		t.Fatal(err)
	}
	rejected(configFile, origin)
	if err := os.WriteFile(fixture, []byte("synthetic-only"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := todoistClient(configFile, origin); err != nil {
		t.Fatalf("fixture credential rejected: %v", err)
	}
}

func TestTodoistWorkerReportsUnavailableStore(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "fixture.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 400*time.Millisecond)
	defer cancel()
	loopTodoist(ctx, todoist.NewBackend(db, nil, nil, time.Now, nil))
	if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
		t.Fatal("worker exited without waiting or reconciling")
	}
}
