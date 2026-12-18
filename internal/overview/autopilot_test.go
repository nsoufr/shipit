package overview

import (
	"context"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/tracking"
)

type autopilotReader struct {
	Reader
	toggle func(context.Context, project.ID, string, uint64) (tracking.AutopilotState, error)
}

func (r autopilotReader) ToggleAutopilot(ctx context.Context, id project.ID, phase string, revision uint64) (tracking.AutopilotState, error) {
	return r.toggle(ctx, id, phase, revision)
}

func TestAutopilotBoardHandlesStaleRevisionAndEmptyPhase(t *testing.T) {
	m := desktopBoard(t, boardSnapshot())
	m.saved.flow.Autopilots = map[string]tracking.AutopilotState{"ship": {Enabled: true, Revision: 2}}
	if m.boardKey("A"); m.menu != nil {
		t.Fatal("legacy reader offered a toggle")
	}
	m.saved.flow.Autopilots = nil
	m.reader = autopilotReader{Reader: m.reader, toggle: func(_ context.Context, id project.ID, phase string, revision uint64) (tracking.AutopilotState, error) {
		equal(t, id, owner)
		equal(t, phase, "ship")
		equal(t, revision, uint64(2))
		return tracking.AutopilotState{}, tracking.ErrConflict
	}}
	if m.boardKey("A"); m.menu != nil {
		t.Fatal("undeclared phase offered a toggle")
	}
	m.saved.flow.Autopilots = map[string]tracking.AutopilotState{"ship": {Enabled: true, Revision: 2}}
	m.saved.flow.Definition.Phases = nil
	m.Update(tea.WindowSizeMsg{Width: 120, Height: 30})
	_, plain := screen(t, m)
	if !strings.Contains(strings.Join(plain, "\n"), "autopilot paused") {
		t.Fatal("trust pause was not marked on the outlined tab")
	}
	m.boardKey("A")
	key(m, '1', 0)
	cmd := key(m, 'y', 0)
	if cmd == nil {
		t.Fatal("the confirmed toggle was not sent")
	}
	if m.boardKey("A"); m.menu != nil {
		t.Fatal("board did not fence overlapping toggles")
	}
	feed(m, settle(cmd))
	_, plain = screen(t, m)
	if !strings.Contains(strings.Join(plain, "\n"), "✕ Subject changed or was removed") || !m.saved.flow.Autopilots["ship"].Enabled {
		t.Fatal("stale toggle changed the snapshot or did not surface the conflict")
	}
}

func TestOverviewTogglesSelectedCardsPhase(t *testing.T) {
	m := desktopBoard(t, boardSnapshot())
	m.selection.phase = 0
	m.cardPhase = "qa"
	m.saved.flow.Autopilots = map[string]tracking.AutopilotState{"qa": {Revision: 4}}
	m.reader = autopilotReader{Reader: m.reader, toggle: func(_ context.Context, id project.ID, phase string, revision uint64) (tracking.AutopilotState, error) {
		equal(t, id, owner)
		equal(t, phase, "qa")
		equal(t, revision, uint64(4))
		return tracking.AutopilotState{Enabled: true, Revision: 5}, nil
	}}

	m.boardKey("shift+a")
	if m.menu == nil {
		t.Fatal("selected card's declared phase did not offer a toggle")
	}
	contains(t, visible(m), "› [1] Turn autopilot on")
	key(m, '1', 0)
	feed(m, settle(key(m, 'y', 0)))
	equal(t, m.saved.flow.Autopilots["qa"], tracking.AutopilotState{Enabled: true, Revision: 5})
	contains(t, visible(m), "✓ QA autopilot on")
}
