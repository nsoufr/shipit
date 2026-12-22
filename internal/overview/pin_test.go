package overview

import (
	"context"
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/contribyard/shipit/internal/daemon"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/tracking"
)

func (f *interactionFixture) SetCardPin(_ context.Context, owner project.ID, task tracking.TaskID, pinned bool) (tracking.CardPin, error) {
	pin := tracking.CardPin{ProjectID: owner, TaskID: task, Pinned: pinned}
	f.pins = append(f.pins, pin)
	return pin, f.writeErr
}

func update(m *Model, msg tea.Msg) tea.Cmd {
	_, cmd := m.Update(msg)
	return cmd
}

func pinBoard(m *Model, cards ...tracking.OverviewCard) {
	m.save(loaded{location: m.selection, board: tracking.OverviewSnapshot{Cards: cards}})
}

func TestPinnedCardsLeadTheBoard(t *testing.T) {
	m := New(t.Context(), newInteractionFixture(t), owner, false)
	m.width, m.height = 100, 30
	m.selection.phase = 2
	pinBoard(m,
		tracking.OverviewCard{TaskID: "task-a", Revision: 1, Title: "Pinned waiting", Status: tracking.StatusWaitingForUser, Pinned: true},
		tracking.OverviewCard{TaskID: "task-b", Revision: 1, Title: "Plain waiting", Status: tracking.StatusWaitingForUser},
		tracking.OverviewCard{TaskID: "task-c", Revision: 1, Title: "Pinned complete", Status: tracking.StatusComplete, Pinned: true},
	)
	var names []string
	var order []tracking.TaskID
	for _, s := range m.sections() {
		names = append(names, s.name)
		for _, card := range s.cards {
			order = append(order, card.TaskID)
		}
	}
	if !slices.Equal(names, []string{"Pinned", "Waiting for user"}) || !slices.Equal(order, []tracking.TaskID{"task-a", "task-c", "task-b"}) {
		t.Fatalf("sections %v order %v", names, order)
	}
	if m.card != "task-a" {
		t.Fatalf("first selection %q, want the first pinned card", m.card)
	}
	view := visible(m)
	contains(t, view, "Pinned 2")
	contains(t, view, "Waiting for user 1")
	if strings.Contains(view, "Complete") {
		t.Fatalf("pinned card kept its status section:\n%s", view)
	}
	// A pinned card shows its status, which its section no longer does.
	cards := m.cards()
	contains(t, ansi.Strip(m.cardLine(cards[0], pinnedLabel)), "◆ Pinned waiting")
	contains(t, ansi.Strip(m.cardLine(cards[2], pinnedLabel)), "✓ Pinned complete")
	if line := m.cardLine(cards[1], labelForStatus(cards[1].Status)); strings.Contains(line, "◆") {
		t.Fatalf("unpinned card shows a status glyph: %q", line)
	}

	// The Pinned section folds and navigates like a status section.
	key(m, tea.KeySpace, 0)
	if m.heading != pinnedSection {
		t.Fatalf("collapse did not select the Pinned header: %q", m.heading)
	}
	contains(t, visible(m), "Pinned 2 ▸")
	key(m, tea.KeyDown, 0)
	if m.card != "task-b" {
		t.Fatalf("down from the Pinned header selected %q", m.card)
	}
	key(m, tea.KeyLeft, 0)
	if m.heading != pinnedSection {
		t.Fatalf("left did not return to the Pinned header: %q %q", m.heading, m.card)
	}
	key(m, tea.KeySpace, 0)
	phase := m.tabPhases()[1]
	m.focus(stop{card: "task-c", phase: phase, status: pinnedSection})

	// A refresh that pins the selected card into a collapsed Pinned section
	// hands the selection to its header.
	m.collapsed[pinnedSection] = true
	m.focus(stop{card: "task-b", phase: phase, status: tracking.StatusWaitingForUser})
	pinBoard(m, tracking.OverviewCard{TaskID: "task-b", Revision: 1, Title: "Plain waiting", Status: tracking.StatusWaitingForUser, Pinned: true})
	if m.heading != pinnedSection || m.card != "" {
		t.Fatalf("selection after pinning into a collapsed section: %q %q", m.heading, m.card)
	}

	_, help := m.helpKeys()
	joined := strings.Join(help, " ")
	contains(t, joined, "Shift+P")
	contains(t, joined, "Pin or unpin the selected card")
}

func TestShiftPTogglesTheSelectedCardPin(t *testing.T) {
	f := newInteractionFixture(t)
	m := New(t.Context(), f, owner, false)
	m.width, m.height = 100, 30
	m.selection.phase = 2
	if cmd := key(m, 'P', tea.ModShift); cmd != nil {
		t.Fatal("pin offered without a snapshot")
	}
	pinBoard(m, tracking.OverviewCard{TaskID: f.value.ID, Revision: f.value.Revision, Title: f.value.Title, Status: tracking.StatusQueued})
	cmd := key(m, 'P', tea.ModShift)
	if cmd == nil {
		t.Fatalf("pin unavailable for %q", (tea.KeyPressMsg{Code: 'P', Mod: tea.ModShift}).String())
	}
	if duplicate := key(m, 'P', tea.ModShift); duplicate != nil {
		t.Fatal("pin accepted while a write was pending")
	}
	if next := update(m, cmd()); next == nil {
		t.Fatal("pin result did not refresh the board")
	}
	if m.result != "" {
		t.Fatalf("successful pin left a message: %q", m.result)
	}
	pinBoard(m, tracking.OverviewCard{TaskID: f.value.ID, Revision: f.value.Revision, Title: f.value.Title, Status: tracking.StatusQueued, Pinned: true})
	cmd = key(m, 'P', tea.ModShift)
	update(m, cmd())
	want := []tracking.CardPin{{ProjectID: owner, TaskID: f.value.ID, Pinned: true}, {ProjectID: owner, TaskID: f.value.ID}}
	if !slices.Equal(f.pins, want) {
		t.Fatalf("pin writes %+v, want %+v", f.pins, want)
	}

	f.writeErr = daemon.ErrUncertainWrite
	cmd = key(m, 'P', tea.ModShift)
	update(m, cmd())
	contains(t, visible(m), "Outcome uncertain")
	key(m, 'r', 0)
	if m.result != "" {
		t.Fatal("pin result survived the next key")
	}

	// A result for a project the board has left changes nothing shown.
	m.result = ""
	m.pinning = true
	update(m, cardPinned{owner: "other", err: daemon.ErrUncertainWrite})
	if m.pinning || m.result != "" {
		t.Fatalf("stale pin result: %v %q", m.pinning, m.result)
	}

	// A collapsed header is not a card.
	m.collapsed = map[tracking.Status]bool{pinnedSection: true}
	m.focus(stop{status: pinnedSection})
	if cmd := key(m, 'P', tea.ModShift); cmd != nil {
		t.Fatal("pin offered on a status header")
	}
	m.loadErr = context.Canceled
	m.collapsed = nil
	m.focus(stop{card: f.value.ID, phase: m.tabPhases()[1], status: pinnedSection})
	if cmd := key(m, 'P', tea.ModShift); cmd != nil {
		t.Fatal("pin offered on a stale board")
	}
}

func TestPinUnavailableWithoutAPinner(t *testing.T) {
	m := New(t.Context(), fakeReader{}, owner, false)
	m.selection.phase = 2
	pinBoard(m, tracking.OverviewCard{TaskID: "task-a", Revision: 1, Title: "Card", Status: tracking.StatusQueued})
	if cmd := key(m, 'P', tea.ModShift); cmd != nil {
		t.Fatal("pin offered without a daemon client")
	}
}
