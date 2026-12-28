package overview

import (
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/contribyard/shipit/internal/tracking"
)

func TestPhaseRangeFollowsVisibleCards(t *testing.T) {
	r := newPhaseReader()
	r.cards[tracking.PhaseBacklog] = []tracking.OverviewCard{
		{TaskID: "a", Revision: 1, Status: tracking.StatusQueued},
		{TaskID: "b", Revision: 2, Status: tracking.StatusRunning},
		{TaskID: "c", Revision: 3, Status: tracking.StatusFailed},
	}
	m := New(t.Context(), r, owner, false)
	m.selection.phase = 1
	apply(m, m.load())
	shift := func(code rune) { m.Update(tea.KeyPressMsg{Code: code, Mod: tea.ModShift}) }
	shift(tea.KeyDown)
	equal(t, m.card, tracking.TaskID("b"))
	equal(t, len(m.cardRange), 2)
	shift(tea.KeyDown)
	shift(tea.KeyDown)
	equal(t, len(m.cardRange), 3)
	shift(tea.KeyUp)
	equal(t, len(m.cardRange), 2)
	apply(m, m.load())
	equal(t, len(m.cardRange), 2)
	r.cards[tracking.PhaseBacklog][1].Revision++
	apply(m, m.load())
	equal(t, len(m.cardRange), 0)
}
