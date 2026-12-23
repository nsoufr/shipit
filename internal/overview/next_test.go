package overview

import (
	"errors"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/contribyard/shipit/internal/tracking"
)

func TestStoppedCardCanMoveWithoutALegacyDecision(t *testing.T) {
	f := newInteractionFixture(t)
	f.value.Phase, f.value.Status, f.value.Stopped = tracking.PhaseBuild, tracking.StatusBlocked, true
	f.value.Plan = tracking.PlanVersion{ArtifactID: "plan", Version: 1}
	m := dispatchBoard(t, f, 3, nil)
	m.height = 40
	// g picks the destination on the board; it no longer opens the task.
	if key(m, 'g', 0) != nil || len(m.details) != 0 {
		t.Fatal("the board shortcut opened the task instead of the picker")
	}
	hasLine(t, m, "          › [4] ■ Blocked · now")
	key(m, tea.KeyEscape, 0)
	apply(m, key(m, tea.KeyEnter, 0))
	contains(t, visible(m), "Task stopped")
	key(m, 'a', 0)
	items := m.detail().confirmation.items
	if len(items) != 2 || items[0].label != "Move card" || items[1].rename == nil {
		t.Fatalf("stopped card actions = %+v", items)
	}
	// The picker lists only what the flow declares, so an unsupported
	// status cannot be chosen.
	key(m, tea.KeyEnter, 0)
	key(m, tea.KeyRight, 0)
	key(m, tea.KeyRight, 0)
	contains(t, visible(m), "[6] ✓ Complete")
	lacks(t, visible(m), "[7]")
	key(m, '7', 0)
	contains(t, visible(m), "Build · Blocked  →  Ship · Queued")
	key(m, '6', 0)
	key(m, 'n', 0)
	enterText(m, "Delivered on main")
	contains(t, visible(m), "Delivered on main")
	apply(m, apply(m, key(m, tea.KeyEnter, 0)))
	want := tracking.CardUpdate{Actor: "overview", Phase: tracking.PhaseShip, Status: tracking.StatusComplete, Summary: "Delivered on main"}
	if len(f.writes) != 1 || f.writes[0].move == nil || *f.writes[0].move != want || f.writes[0].revision != f.value.Revision {
		t.Fatalf("move of stopped card = %+v", f.writes)
	}
}

func TestDecisionRefusalOutcomes(t *testing.T) {
	for err, want := range map[error]string{
		tracking.ErrDecisionRevision: "Subject changed",
		errors.New("other"):          "Action denied",
	} {
		if got := actionOutcome(err, "ok"); !strings.Contains(got, want) {
			t.Fatalf("%v: %q", err, got)
		}
	}
}
