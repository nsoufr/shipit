package overview

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/tracking"
)

type boardRetryResult struct {
	owner project.ID
	err   error
}

func (m *Model) retryCard() tea.Cmd {
	client, ok := m.interactions.(cardMover)
	if !ok || !m.hasData || m.loadErr != nil || m.retrying {
		return nil
	}
	cards := m.cards()
	i := slices.IndexFunc(cards, m.selected)
	if i < 0 || cards[i].Status != tracking.StatusFailed {
		return nil
	}
	card, owner := cards[i], m.selection.owner
	m.retrying, m.retryMessage = true, ""
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(m.ctx, 5*time.Second)
		defer cancel()
		_, err := client.MoveCard(ctx, owner, card.TaskID, card.Revision, tracking.CardUpdate{
			Phase: card.phase, Status: tracking.StatusQueued, Actor: "overview", Summary: "Retry failed card from the board.",
		})
		return boardRetryResult{owner, err}
	}
}

func (m *Model) cardSchedulingMark(card boardCard) string {
	if card.Status == tracking.StatusQueued && card.Retry.Attempt > 0 {
		if remaining := card.Retry.NotBefore.Sub(m.now()); remaining > 0 {
			unit := time.Second
			if remaining >= time.Minute {
				unit = time.Minute
			}
			delay := (remaining + unit - 1).Truncate(unit)
			label := delay.String()
			if unit == time.Minute {
				label = strings.TrimSuffix(label, "0s")
				if delay >= time.Hour && delay%time.Hour == 0 {
					label = strings.TrimSuffix(label, "0m")
				}
			}
			return fmt.Sprintf("retry %d/%d · in %s", card.Retry.Attempt+1, card.Retry.Limit, label)
		}
	}
	if card.Status == tracking.StatusBlocked && card.PrerequisiteWait != "" {
		return "waits " + safe(card.PrerequisiteWait)
	}
	return ""
}
