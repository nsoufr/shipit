package overview

import (
	"fmt"
	"strings"

	"github.com/contribyard/shipit/internal/tracking"
)

// decisionLabels name each decision as the a Workflow actions menu offers
// it. Retry QA stays a CLI decision because it can need a PR source or a
// baseline recovery.
var decisionLabels = map[tracking.DecisionAction]string{
	tracking.Release:         "Release reviewed plan",
	tracking.Repair:          "Request repair",
	tracking.ReturnToShaping: "Return to shaping",
	tracking.Stop:            "Stop",
	tracking.Complete:        "Mark done outside Shipit",
}

// nextStep is the "Next:" suggestion for a task's typed state: why the phase
// skill cannot act and the decision needed first, and the decisions the
// state waits on. When the phase skill can act, its s row is the suggestion. Decisions come from the daemon's own
// check of the canonical task; display text never feeds it.
type nextStep struct {
	blocked string
	// halted is a stopped task or one completed outside Shipit: no phase
	// skill acts on it.
	halted    bool
	decisions []tracking.DecisionAction
	// retryQA is the Retry QA decision, which only the CLI records.
	retryQA bool
}

// suggest derives the suggestion from a canonical phase and status and the
// decisions the daemon allows. A stopped task is blocked and only a task
// completed outside Shipit is complete in Ship.
func suggest(phase tracking.Phase, status tracking.Status, decisions []tracking.DecisionAction) nextStep {
	halted := status == tracking.StatusBlocked || phase == tracking.PhaseShip && status == tracking.StatusComplete
	n := nextStep{halted: halted}
	if status == tracking.StatusFailed || halted {
		for _, action := range decisions {
			// Release needs a reviewed plan preview.
			switch action {
			case tracking.Release:
			case tracking.RetryQA:
				n.retryQA = true
			default:
				n.decisions = append(n.decisions, action)
			}
		}
	}
	skill := phaseSkills[phase].skill
	switch {
	case halted || skill == "":
	case (phase == tracking.PhaseBuild || phase == tracking.PhaseQA) && status != tracking.StatusRunning:
		// shipit-delegate and shipit-qa act only inside the daemon's run.
		n.blocked = fmt.Sprintf("%s acts only in a running daemon %s run, and this task is %s.", skill, phaseName(phase), strings.ToLower(statusText(status)))
		if len(n.decisions) != 0 {
			n.blocked += " Record a decision first: a → " + n.decisionList() + "."
		} else {
			n.blocked += " The daemon starts the run when execution is enabled."
		}
	}
	return n
}

func statusText(status tracking.Status) string {
	for _, l := range boardStatuses {
		if l.status == status {
			return l.name
		}
	}
	return safe(string(status))
}

func (n nextStep) decisionList() string {
	labels := make([]string, len(n.decisions))
	for i, action := range n.decisions {
		labels[i] = decisionLabels[action]
	}
	return strings.Join(labels, " · ")
}

// text is the plain suggestion, or nothing.
func (n nextStep) text() string {
	var parts []string
	if len(n.decisions) != 0 {
		parts = append(parts, "a → "+n.decisionList())
	}
	if n.retryQA {
		parts = append(parts, "shipit task decision retry-qa")
	}
	return strings.Join(parts, "  or  ")
}
