package overview

import (
	"context"
	"slices"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/tracking"
)

// pinnedSection keys the Pinned section among the status sections for
// folding and header selection. It is board view state, never a status the
// daemon records.
const pinnedSection tracking.Status = "pinned"

// pinnedLabel heads the section of pinned cards, above every status.
var pinnedLabel = statusLabel{pinnedSection, "◈", nil, "Pinned"}

type cardPinner interface {
	SetCardPin(context.Context, project.ID, tracking.TaskID, bool) (tracking.CardPin, error)
}

type cardPinned struct {
	owner project.ID
	err   error
}

// sectionKey is the board section a card is listed in: Pinned for a pinned
// card, otherwise its status.
func sectionKey(card boardCard) tracking.Status {
	if card.Pinned {
		return pinnedSection
	}
	return card.Status
}

// statusLabelOf is the label of a card's status. Pinned cards show its
// glyph because their section no longer names their status.
func statusLabelOf(card boardCard) statusLabel {
	i := slices.IndexFunc(boardStatuses, func(l statusLabel) bool { return l.status == card.Status })
	return boardStatuses[i]
}

// pinCard pins the selected card, or unpins a pinned one. A pin covers
// every card of the task and is recorded by the daemon for every overview.
func (m *Model) pinCard() tea.Cmd {
	client, ok := m.interactions.(cardPinner)
	if !ok || !m.hasData || m.loadErr != nil || m.pinning {
		return nil
	}
	cards := m.cards()
	i := slices.IndexFunc(cards, m.selected)
	if i < 0 {
		return nil
	}
	card, owner := cards[i], m.selection.owner
	m.pinning = true
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(m.ctx, 5*time.Second)
		defer cancel()
		_, err := client.SetCardPin(ctx, owner, card.TaskID, !card.Pinned)
		return cardPinned{owner, err}
	}
}

func (m *Model) acceptPin(msg cardPinned) tea.Cmd {
	m.pinning = false
	if msg.err != nil && msg.owner == m.selection.owner {
		m.result = m.tint("✕ "+actionOutcome(msg.err, ""), toneFailure)
	}
	return m.load()
}
