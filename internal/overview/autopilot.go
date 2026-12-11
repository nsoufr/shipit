package overview

import (
	"context"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/tracking"
)

type autopilotToggler interface {
	ToggleAutopilot(context.Context, project.ID, string, uint64) (tracking.AutopilotState, error)
}

type autopilotToggled struct {
	owner project.ID
	phase tracking.Phase
	state tracking.AutopilotState
	err   error
}

func (m *Model) autopilotPhase() tracking.Phase {
	if m.selection.phase > 0 {
		return m.tabPhases()[m.selection.phase-1]
	}
	return m.cardPhase
}

func (m *Model) toggleAutopilot() tea.Cmd {
	client, ok := m.reader.(autopilotToggler)
	if !ok || !m.hasData || m.autopilotPending {
		return nil
	}
	phase, owner := m.autopilotPhase(), m.selection.owner
	state, ok := m.saved.flow.Autopilots[string(phase)]
	if !ok {
		return nil
	}
	m.autopilotPending, m.autopilotError = true, false
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(m.ctx, 5*time.Second)
		defer cancel()
		updated, err := client.ToggleAutopilot(ctx, owner, string(phase), state.Revision)
		return autopilotToggled{owner, phase, updated, err}
	}
}

func (m *Model) acceptAutopilot(msg autopilotToggled) tea.Cmd {
	m.autopilotPending = false
	if msg.owner == m.selection.owner {
		m.autopilotError = msg.err != nil
		if m.saved.flow.Autopilots != nil && msg.err == nil {
			m.saved.flow.Autopilots[string(msg.phase)] = msg.state
		}
	}
	return m.load()
}
