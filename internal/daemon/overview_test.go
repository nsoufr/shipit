package daemon

import (
	"errors"
	"testing"

	"github.com/contribyard/shipit/internal/tracking"
)

func TestOverviewClientRejectsInvalidScopeBeforeDial(t *testing.T) {
	_, err := (Client{}).Overview(t.Context(), tracking.OverviewRequest{Phase: tracking.PhaseTAD})
	if !errors.Is(err, tracking.ErrInvalid) {
		t.Fatalf("invalid overview request reached socket: %v", err)
	}
}
