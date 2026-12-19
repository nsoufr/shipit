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
	apply(m, key(m, 'g', 0))
	if items := m.detail().confirmation.items; len(items) != 1 || items[0].move == nil {
		t.Fatalf("board shortcut did not open a canonical move: %+v", items)
	}
	key(m, tea.KeyEscape, 0)
	contains(t, visible(m), "Task stopped")
	key(m, 'a', 0)
	items := m.detail().confirmation.items
	if len(items) != 2 || items[0].move == nil || items[1].rename == nil {
		t.Fatalf("stopped card actions = %+v", items)
	}
	if before, err := items[0].withInput([]string{"operator", "ship", "missing", "Invalid status"}); err == nil || before.move != nil {
		t.Fatalf("move accepted unsupported status: %+v, %v", before, err)
	}
	key(m, tea.KeyEnter, 0)
	for _, value := range []string{"operator", "ship", "complete", "Delivered on main"} {
		enterText(m, value)
		key(m, tea.KeyEnter, 0)
	}
	contains(t, visible(m), "Delivered on main")
	apply(m, apply(m, key(m, 'y', 0)))
	want := tracking.CardUpdate{Actor: "operator", Phase: tracking.PhaseShip, Status: tracking.StatusComplete, Summary: "Delivered on main"}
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
