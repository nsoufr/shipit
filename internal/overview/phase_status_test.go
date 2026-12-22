package overview

import (
	"slices"
	"testing"

	"github.com/contribyard/shipit/internal/flow"
	"github.com/contribyard/shipit/internal/tracking"
)

func TestPhaseStatusBoardOrderAndMoveHelp(t *testing.T) {
	m := New(t.Context(), nil, "", false)
	m.saved.board.FlowPhases = []string{"build", "qa"}
	m.saved.board.PhaseStatuses = map[string][]string{
		"build": {"queued", "review-other", "em-revisao"},
		"qa":    {"em_revisao", "queued", "review-other"},
	}
	cards := []boardCard{
		{OverviewCard: tracking.OverviewCard{Status: "em_revisao", Title: "Selected"}, phase: "qa"},
		{OverviewCard: tracking.OverviewCard{Status: "review-other", Title: "Ordinary title"}, phase: "qa"},
		{OverviewCard: tracking.OverviewCard{Status: "queued", Title: "Queued for work"}, phase: "qa"},
		{OverviewCard: tracking.OverviewCard{Status: "historical", Title: "Historical"}, phase: "prior"},
	}
	m.saved.all = cards
	sectionOrder := func(want ...tracking.Status) {
		t.Helper()
		var got []tracking.Status
		for _, section := range m.sections() {
			got = append(got, section.status)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("sections = %v, want %v", got, want)
		}
	}
	sectionOrder("queued", "review-other", "em_revisao", "historical")
	m.query = "REVIEW-OTHER"
	sectionOrder("review-other")
	m.query = ""
	m.selection.phase = 4
	for _, card := range cards[:3] {
		m.saved.board.Cards = append(m.saved.board.Cards, card.OverviewCard)
	}
	sectionOrder("em_revisao", "queued", "review-other")

	move := intent{move: &tracking.CardUpdate{}, moveFlow: flow.Definition{
		Phases: []flow.Phase{{Name: "qa", Statuses: m.saved.board.PhaseStatuses["qa"]}}, Done: "qa",
	}}
	if got := move.moveStatusPrompt("qa"); got != "Status (em_revisao, queued, review-other)" {
		t.Fatalf("status help = %q", got)
	}
	if got := move.moveStatusPrompt("elsewhere"); got != "Status (queued, running, waiting_for_user, blocked, failed, complete)" {
		t.Fatalf("unknown phase help = %q", got)
	}
	got, err := move.withInput([]string{"operator", "qa", "em_revisao", "Awaiting review"})
	if err != nil || got.move.Status != "em_revisao" {
		t.Fatalf("custom move = %+v, %v", got.move, err)
	}
	got, err = move.withInput([]string{"operator", "elsewhere", "queued", "Awaiting assignment"})
	if err != nil || got.move.Status != tracking.StatusQueued {
		t.Fatalf("unknown phase move = %+v, %v", got.move, err)
	}
}

func TestPhaseStatusPinnedCardAndPinnedStatusKeepSeparateSections(t *testing.T) {
	m := New(t.Context(), nil, "", false)
	m.saved.board.FlowPhases = []string{"qa"}
	m.saved.board.PhaseStatuses = map[string][]string{"qa": {"queued", "pinned", "em_revisao"}}
	m.saved.all = []boardCard{
		{OverviewCard: tracking.OverviewCard{Status: "em_revisao", Title: "Pinned card", Pinned: true}, phase: "qa"},
		{OverviewCard: tracking.OverviewCard{Status: "pinned", Title: "Ordinary card"}, phase: "qa"},
	}
	sections := m.sections()
	if len(sections) != 2 || len(sections[0].cards) != 1 || len(sections[1].cards) != 1 ||
		sections[0].cards[0].Title != "Pinned card" || sections[1].cards[0].Title != "Ordinary card" {
		t.Fatalf("unexpected sections: %+v", sections)
	}
	if got := labelForStatus(sections[0].cards[0].Status); got.name != "em_revisao" {
		t.Fatalf("pinned custom status label = %+v", got)
	}
}
