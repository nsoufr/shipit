package overview

import (
	"context"
	"errors"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/contribyard/shipit/internal/flow"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/tracking"
)

type flowFixtureReader struct {
	fakeReader
	view    tracking.FlowView
	flowErr error
}

func (r *flowFixtureReader) Flow(context.Context, project.ID, string) (tracking.FlowView, error) {
	return r.view, r.flowErr
}

func TestCustomFlowDrawsOrderedTabsAndRetainsHistoricalCards(t *testing.T) {
	r := &flowFixtureReader{view: tracking.FlowView{Source: "user", Definition: flow.Definition{
		Phases: []flow.Phase{{Name: "intake"}, {Name: "verify"}}, Done: "verify",
	}}}
	r.board = func(_ context.Context, q tracking.OverviewRequest) (tracking.OverviewSnapshot, error) {
		result := tracking.OverviewSnapshot{OverviewRequest: q, Name: "Flow fixture", At: boardAt,
			PhaseCounts: map[tracking.Phase]int{"overview": 2, "intake": 1, "verify": 0}}
		card := tracking.OverviewCard{TaskID: "task-b1", Title: "New card", Status: tracking.StatusQueued}
		switch q.Phase {
		case "overview":
			card.Phase = "intake"
			result.Cards = []tracking.OverviewCard{card, {TaskID: "task-h1", Title: "Historical card", Phase: tracking.PhaseBuild, Status: tracking.StatusComplete}}
		case "intake":
			result.Cards = []tracking.OverviewCard{card}
		case "verify":
		default:
			t.Fatalf("unexpected phase: %s", q.Phase)
		}
		return result, nil
	}
	m := New(t.Context(), r, owner, false)
	apply(m, m.load())
	contains(t, plainView(m), "Overview 2   intake 1   verify 0")
	contains(t, plainView(m), "Historical card")
	apply(m, key(m, tea.KeyTab, 0))
	equal(t, m.saved.board.Phase, tracking.Phase("intake"))
	contains(t, plainView(m), "New card")
	apply(m, key(m, tea.KeyTab, 0))
	equal(t, m.saved.board.Phase, tracking.Phase("verify"))
	r.view.Definition.Phases[0], r.view.Definition.Phases[1] = r.view.Definition.Phases[1], r.view.Definition.Phases[0]
	apply(m, key(m, 'r', 0))
	equal(t, m.saved.board.Phase, tracking.Phase("verify"))
	equal(t, m.selection.phase, 1)
	r.view.Definition.Phases = r.view.Definition.Phases[1:]
	apply(m, key(m, 'r', 0))
	equal(t, m.selection.phase, 0)
	contains(t, plainView(m), "Historical card")
}

func TestDefaultFlowBoardUsesCanonicalOverview(t *testing.T) {
	r := &flowFixtureReader{view: tracking.FlowView{ProjectID: owner, Source: "default", Definition: flow.Default()}}
	r.board = func(_ context.Context, request tracking.OverviewRequest) (tracking.OverviewSnapshot, error) {
		if request.ProjectID != owner || request.Phase != "overview" {
			t.Fatalf("default flow should query canonical overview: %+v", request)
		}
		return tracking.OverviewSnapshot{OverviewRequest: request, Name: "Default fixture", At: boardAt,
			Cards: []tracking.OverviewCard{{TaskID: "retained", Phase: "archived-phase", Status: tracking.StatusComplete, Title: "Historical custom card"}}}, nil
	}
	m := New(t.Context(), r, owner, false)
	apply(m, m.load())
	contains(t, visible(m), "Historical custom card")
	contains(t, visible(m), "Backlog")
	r.flowErr = errors.New("flow unavailable")
	apply(m, m.load())
	equal(t, m.loadErr, r.flowErr)
	contains(t, visible(m), "Historical custom card")
}
