package trackingsmoke

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
	"github.com/contribyard/shipit/internal/tracking"
)

func TestExecutionAdmissionSmoke(t *testing.T) {
	dir := t.TempDir()
	cfg, err := config.Load(filepath.Join(dir, "absent-config.json"))
	check(t, err)
	path := filepath.Join(dir, "admission.db")
	db, err := store.Open(path)
	check(t, err)
	t.Cleanup(func() { check(t, db.Close()) })
	clock := func() time.Time { return time.Date(2026, 7, 4, 12, 34, 56, 987, time.UTC) }
	local := tracking.NewLocal(db, clock)
	owner := project.ID(strings.Repeat("a", 64))
	_, err = local.CreateProject(owner, tracking.ProjectDraft{Name: "Synthetic repository"})
	check(t, err)
	first, err := local.CreateTask(owner, tracking.NewTask{Title: "Follow up", Priority: tracking.P2})
	check(t, err)
	second, err := local.CreateTask(owner, tracking.NewTask{Title: "Investigate first", Priority: tracking.P1})
	check(t, err)
	ledger := local.Reservations(cfg)
	selectNext, ok := any(ledger).(interface {
		SelectAndReserve(project.ID, tracking.DependencyProofReader) (tracking.Reservation, bool, error)
	})
	if !ok {
		t.Fatal("missing project selection and admission")
	}
	claim, selected, err := selectNext.SelectAndReserve(owner, nil)
	check(t, err)
	if selected || claim != (tracking.Reservation{}) {
		t.Fatalf("paused selection = %+v, %t", claim, selected)
	}
	_, err = local.EnableProjectExecution(owner, 0, "operator")
	check(t, err)
	high, selected, err := selectNext.SelectAndReserve(owner, nil)
	check(t, err)
	if !selected || !high.ID.Valid() || high.TaskID != second.ID || high.TaskRevision != second.Revision ||
		high.ProjectID != owner || high.ReservedAt != clock() {
		t.Fatalf("higher-priority selection = %+v, %t", high, selected)
	}
	low, selected, err := selectNext.SelectAndReserve(owner, nil)
	check(t, err)
	if !selected || !low.ID.Valid() || low.ID == high.ID || low.TaskID != first.ID || low.TaskRevision != first.Revision {
		t.Fatalf("selection with first claim active = %+v, %t", low, selected)
	}
	claim, selected, err = selectNext.SelectAndReserve(owner, nil)
	check(t, err)
	if selected || claim != (tracking.Reservation{}) {
		t.Fatalf("fully claimed selection = %+v, %t", claim, selected)
	}

	check(t, db.Close())
	db, err = store.Open(path)
	check(t, err)
	local = tracking.NewLocal(db, clock)
	ledger = local.Reservations(cfg)
	for _, want := range []tracking.Reservation{high, low} {
		got, err := ledger.ActiveForTask(owner, want.TaskID)
		check(t, err)
		if got != want {
			t.Fatalf("reopened claim = %+v, want %+v", got, want)
		}
		task, err := local.GetTask(owner, want.TaskID)
		check(t, err)
		if task.Revision != want.TaskRevision || task.Phase != tracking.PhaseBacklog || task.Status != tracking.StatusQueued {
			t.Fatalf("admission changed workflow: %+v", task)
		}
	}
	events, err := db.Events(0, 20)
	check(t, err)
	if len(events) != 6 || events[4].Namespace != "execution.reservations" || events[5].Namespace != events[4].Namespace {
		t.Fatalf("expected exactly two reservation events after enable: %+v", events)
	}
	t.Log("selected in priority order, skipped active claims, and reopened two reservations with real bbolt")
}
