package overview

import (
	"fmt"
	"strings"
	"time"

	"github.com/contribyard/shipit/internal/tracking"
)

// cardSchedulingMark is the scheduling column of a card row: the next
// retry during backoff, the first unmet prerequisite of a daemon-blocked
// card, or the runs of a failed card.
func (m *Model) cardSchedulingMark(card boardCard) string {
	if card.Status == tracking.StatusQueued && card.Retry.Attempt > 0 {
		if remaining := card.Retry.NotBefore.Sub(m.now()); remaining > 0 {
			unit := time.Second
			if remaining > time.Minute {
				unit = time.Minute
			}
			delay := (remaining + unit - 1).Truncate(unit)
			label := delay.String()
			if delay >= time.Minute {
				label = strings.TrimSuffix(label, "0s")
				if delay >= time.Hour && delay%time.Hour == 0 {
					label = strings.TrimSuffix(label, "0m")
				}
			}
			return fmt.Sprintf("retry %d/%d · in %s", card.Retry.Attempt, card.Retry.Limit, label)
		}
	}
	if card.Status == tracking.StatusBlocked && card.PrerequisiteWait != "" {
		return "waits " + safe(card.PrerequisiteWait)
	}
	if card.Status == tracking.StatusFailed && card.FailedRuns.Runs > 0 {
		return fmt.Sprintf("%d/%d runs", card.FailedRuns.Runs, card.FailedRuns.Limit)
	}
	return ""
}
