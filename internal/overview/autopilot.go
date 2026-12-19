package overview

import (
	"context"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/tracking"
)

// autopilotToggler turns a phase's autopilot on or off, fenced by the
// displayed autopilot revision. The phase menu confirms it first.
type autopilotToggler interface {
	ToggleAutopilot(context.Context, project.ID, string, uint64) (tracking.AutopilotState, error)
}
