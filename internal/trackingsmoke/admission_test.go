package trackingsmoke

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/flow"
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
	view := establishAutopilot(t, local, owner, 2)
	claim, selected, err := local.SelectAutopilot(view, "backlog")
	check(t, err)
	if selected.ID != "" || claim != (tracking.Reservation{}) {
		t.Fatalf("paused selection = %+v, %+v", claim, selected)
	}
	_, err = local.EnableProjectExecution(owner, 0, "operator")
	check(t, err)
	high, selected, err := local.SelectAutopilot(view, "backlog")
	check(t, err)
	if selected.ID != second.ID || !high.ID.Valid() || high.TaskID != second.ID || high.TaskRevision != second.Revision ||
		high.ProjectID != owner || high.ReservedAt != clock() {
		t.Fatalf("higher-priority selection = %+v, %+v", high, selected)
	}
	low, selected, err := local.SelectAutopilot(view, "backlog")
	check(t, err)
	if selected.ID != first.ID || !low.ID.Valid() || low.ID == high.ID || low.TaskID != first.ID || low.TaskRevision != first.Revision {
		t.Fatalf("selection with first claim active = %+v, %+v", low, selected)
	}
	claim, selected, err = local.SelectAutopilot(view, "backlog")
	if !errors.Is(err, tracking.ErrReservationCapacity) || selected.ID != "" || claim != (tracking.Reservation{}) {
		t.Fatalf("phase at capacity = %+v, %+v, %v", claim, selected, err)
	}

	check(t, db.Close())
	db, err = store.Open(path)
	check(t, err)
	local = tracking.NewLocal(db, clock)
	ledger := local.Reservations(cfg)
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
	if len(events) != 7 || events[5].Namespace != "execution.reservations" || events[6].Namespace != events[5].Namespace {
		t.Fatalf("expected exactly two reservation events after enable: %+v", events)
	}
	t.Log("selected in priority order, skipped active claims, and reopened two reservations with real bbolt")
}

func establishAutopilot(t *testing.T, local *tracking.Local, owner project.ID, limit int) tracking.FlowView {
	t.Helper()
	definition := flow.Default()
	definition.Phases[0].Autopilot = &flow.Autopilot{Concurrency: &limit, Skill: "shipit-investigate", Harness: "codex", Default: "on"}
	view, err := local.ObserveAutopilots(context.Background(), tracking.FlowView{ProjectID: owner, Definition: definition}, "", 0)
	check(t, err)
	if !view.Autopilots[string(tracking.PhaseBacklog)].Enabled {
		t.Fatalf("new project did not initialize the declared autopilot: %+v", view.Autopilots)
	}
	return view
}
