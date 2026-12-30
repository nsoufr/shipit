package overview

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/contribyard/shipit/internal/flow"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/skills"
	"github.com/contribyard/shipit/internal/tracking"
)

func TestPhaseRangeFollowsVisibleCards(t *testing.T) {
	r := newPhaseReader()
	r.cards[tracking.PhaseBacklog] = []tracking.OverviewCard{
		{TaskID: "a", Revision: 1, Status: tracking.StatusQueued},
		{TaskID: "b", Revision: 2, Status: tracking.StatusRunning},
		{TaskID: "c", Revision: 3, Status: tracking.StatusFailed},
	}
	m := New(t.Context(), r, owner, false)
	m.selection.phase = 1
	apply(m, m.load())
	shift := func(code rune) { m.Update(tea.KeyPressMsg{Code: code, Mod: tea.ModShift}) }
	shift(tea.KeyDown)
	equal(t, m.card, tracking.TaskID("b"))
	equal(t, len(m.cardRange), 2)
	shift(tea.KeyDown)
	shift(tea.KeyDown)
	equal(t, len(m.cardRange), 3)
	shift(tea.KeyUp)
	equal(t, len(m.cardRange), 2)
	apply(m, m.load())
	equal(t, len(m.cardRange), 2)
	r.cards[tracking.PhaseBacklog][1].Revision++
	apply(m, m.load())
	equal(t, len(m.cardRange), 0)
}

func TestPhaseRangeReviewsOneSkillAndStartsOnlyOnce(t *testing.T) {
	r := newPhaseReader()
	r.cards[tracking.PhaseBacklog] = []tracking.OverviewCard{
		{TaskID: "first", Title: "First card", Revision: 11, Status: tracking.StatusQueued, Pinned: true},
		{TaskID: "second", Title: "Second card", Revision: 12, Status: tracking.StatusRunning},
	}
	m := New(t.Context(), r, owner, false)
	m.selection.phase = 1
	m.width, m.height = 130, 26
	apply(m, m.load())
	view := tracking.FlowView{Definition: flow.Definition{Phases: []flow.Phase{
		{Name: string(tracking.PhaseBacklog), Skills: map[string]string{"alpha": "alpha/SKILL.md", "beta": "beta/SKILL.md"}},
	}}}
	m.saved.flow = view
	contains(t, strings.Join(m.helpView(), " "), "Extend or shrink a card range")
	key(m, tea.KeyDown, tea.ModShift)
	contains(t, visible(m), "2 selected")
	contains(t, visible(m), "✓")
	key(m, 's', 0)
	contains(t, visible(m), "Install tmux and reopen Shipit")
	m.SetSessions(&fakeSessions{}, "")
	starts := 0
	m.SetBatchLauncher(func(_ context.Context, requests []Dispatch) []string {
		starts++
		equal(t, len(requests), 2)
		for i, request := range requests {
			card := r.cards[tracking.PhaseBacklog][i]
			equal(t, request.Skill, "beta")
			equal(t, request.Revision, card.Revision)
			equal(t, request.TaskID, card.TaskID)
			prompt := "/beta Shipit task " + string(card.TaskID) + " in project " + string(owner) + " (backlog, revision "
			if !strings.HasPrefix(request.Prompt, prompt) || !strings.HasSuffix(request.Prompt, "session "+request.Token+"): "+card.Title) {
				t.Fatalf("prompt: %s", request.Prompt)
			}
		}
		if requests[0].Token == requests[1].Token {
			t.Fatal("requests share a token")
		}
		return []string{"first · Started session-1", "second · Uncertain"}
	})
	m.SetDispatchCheck(func(project.ID, Harness) (string, string) { return "/fixture", "" })
	m.SetSkillInstalled(func(Harness, string) bool { return true })
	key(m, 's', 0)
	contains(t, visible(m), "Choose a phase skill")
	key(m, tea.KeyDown, 0)
	key(m, tea.KeyEnter, 0)
	contains(t, visible(m), "Review 2 cards")
	contains(t, visible(m), "Directory /fixture")
	contains(t, visible(m), "first · revision 11 · First card")
	m.batchLines(3)
	key(m, tea.KeyEscape, 0)
	equal(t, starts, 0)
	key(m, 's', 0)
	key(m, tea.KeyDown, 0)
	key(m, tea.KeyEnter, 0)
	cmd := key(m, tea.KeyEnter, 0)
	if cmd == nil || key(m, tea.KeyEnter, 0) != nil {
		t.Fatal("expected exactly one submission")
	}
	contains(t, visible(m), "Starting reviewed background sessions")
	apply(m, cmd)
	equal(t, starts, 1)
	contains(t, visible(m), "second · Uncertain")
	key(m, tea.KeyUp, 0)
	key(m, tea.KeyDown, 0)
	key(m, tea.KeyEscape, 0)
	equal(t, len(m.cardRange), 0)

	// A refresh during scrolled review discards the review without
	// substituting a newly changed card.
	key(m, tea.KeyUp, tea.ModShift)
	key(m, 's', 0)
	key(m, tea.KeyEnter, 0)
	key(m, tea.KeyDown, 0)
	r.cards[tracking.PhaseBacklog][0].Revision++
	apply(m, m.load())
	contains(t, visible(m), "Selection changed. No sessions started.")
	if key(m, tea.KeyEnter, 0) != nil {
		t.Fatal("submitted stale review")
	}
	key(m, tea.KeyEscape, 0)
}

func TestPhaseRangeReviewRefusals(t *testing.T) {
	m := New(t.Context(), newPhaseReader(), owner, false)
	m.SetSessions(&fakeSessions{}, "")
	m.SetBatchLauncher(func(context.Context, []Dispatch) []string { t.Fatal("unexpected launch"); return nil })
	m.cardPhase = tracking.PhaseBacklog
	m.openBatch()
	contains(t, m.result, "no skill")
	m.saved.flow.Definition = flow.Default()
	m.SetDispatchCheck(func(project.ID, Harness) (string, string) { return "", "missing harness" })
	m.openBatch()
	contains(t, m.batch.lines[0], "missing harness")
	m.SetDispatchCheck(func(project.ID, Harness) (string, string) { return "/fixture", "" })
	m.SetProjectSkill(func(tracking.FlowView, tracking.Phase, Harness, string) (skills.Document, bool, error) {
		return skills.Document{}, false, errors.New("skill changed")
	})
	m.openBatch()
	contains(t, m.batch.lines[0], "skill changed")
}

func TestPhaseRangeSkipsCollapsedCardsAndClearsOnEscape(t *testing.T) {
	r := newPhaseReader()
	r.cards[tracking.PhaseBacklog] = []tracking.OverviewCard{
		{TaskID: "first", Revision: 1, Status: tracking.StatusQueued, Pinned: true},
		{TaskID: "hidden", Revision: 2, Status: tracking.StatusRunning},
		{TaskID: "last", Revision: 3, Status: tracking.StatusFailed},
	}
	m := New(t.Context(), r, owner, false)
	apply(m, m.load())
	key(m, tea.KeyDown, tea.ModShift)
	equal(t, len(m.cardRange), 0)
	m.selection.phase = 1
	apply(m, m.load())
	m.collapsed = map[tracking.Status]bool{tracking.StatusRunning: true}
	key(m, tea.KeyDown, tea.ModShift)
	equal(t, len(m.cardRange), 2)
	equal(t, m.card, tracking.TaskID("last"))
	key(m, tea.KeyEscape, 0)
	equal(t, len(m.cardRange), 0)
	equal(t, m.selection.owner, owner)
}

func TestPhaseRangeInlineReviewAndRefreshError(t *testing.T) {
	r := newPhaseReader()
	r.cards[tracking.PhaseBacklog] = []tracking.OverviewCard{
		{TaskID: "first", Revision: 1, Status: tracking.StatusQueued},
		{TaskID: "last", Revision: 2, Status: tracking.StatusQueued},
	}
	m := New(t.Context(), r, owner, false)
	m.selection.phase = 1
	m.width, m.height = 120, 28
	apply(m, m.load())
	m.saved.flow.Definition = flow.Default()
	m.SetSessions(&fakeSessions{}, "")
	m.SetBatchLauncher(func(context.Context, []Dispatch) []string { t.Fatal("unexpected launch"); return nil })
	m.SetSkillInstalled(func(Harness, string) bool { return false })
	doc, err := (skills.Source{}).Skill("shipit-investigate", "shipit-investigate/SKILL.md")
	if err != nil {
		t.Fatal(err)
	}
	m.SetProjectSkill(func(tracking.FlowView, tracking.Phase, Harness, string) (skills.Document, bool, error) {
		return doc, false, nil
	})
	key(m, tea.KeyDown, tea.ModShift)
	key(m, 's', 0)
	contains(t, visible(m), "sent inline")
	contains(t, strings.Join(m.helpView(), " "), "Batch dispatch")
	r.fail = tracking.PhaseBacklog
	apply(m, m.load())
	equal(t, m.batch, (*batchReview)(nil))
	r.fail = ""
	apply(m, m.load())
	m.saved.flow.Definition = flow.Default()
	m.saved.flow.Definition.Phases[0].Skills = map[string]string{"missing": "missing/SKILL.md"}
	m.SetProjectSkill(nil)
	key(m, tea.KeyUp, tea.ModShift)
	key(m, 's', 0)
	contains(t, visible(m), "Cannot send this skill inline")
}

func TestBatchReviewScrollsEveryFieldInShortTerminal(t *testing.T) {
	m := New(t.Context(), newPhaseReader(), owner, false)
	m.width, m.height = 40, 8
	m.batch = &batchReview{requests: []Dispatch{
		{Harness: Claude, Skill: "a-very-long-skill-name-with-a-visible-end", Dir: "/workspace/" + strings.Repeat("deep-directory/", 22) + "directory-end", Title: strings.Repeat("first title ", 27) + "first-end"},
		{Title: strings.Repeat("second title ", 10) + "second-end"},
	}}
	var screens strings.Builder
	for range 40 {
		screens.WriteString(visible(m))
		key(m, tea.KeyDown, 0)
	}
	for _, want := range []string{"Claude", "visible-end", "directory-end", "first-end", "second-end"} {
		contains(t, strings.Join(strings.Fields(screens.String()), ""), want)
	}
	m.height = 7
	if key(m, tea.KeyEnter, 0) != nil {
		t.Fatal("launched when terminal was too small to display the review")
	}
}

func TestBatchReviewShowsLaunchProfileAndAllowsQuitWhenTooSmall(t *testing.T) {
	r := newPhaseReader()
	r.cards[tracking.PhaseBacklog] = []tracking.OverviewCard{
		{TaskID: "first", Title: "First card", Revision: 1, Status: tracking.StatusQueued},
		{TaskID: "second", Title: "Second card", Revision: 2, Status: tracking.StatusQueued},
	}
	m := New(t.Context(), r, owner, false)
	m.selection.phase = 1
	m.Update(tea.WindowSizeMsg{Width: 130, Height: 28})
	apply(m, m.load())
	m.saved.flow.Definition = flow.Default()
	m.SetSessions(&fakeSessions{}, "")
	m.SetBatchLauncher(func(context.Context, []Dispatch) []string {
		t.Fatal("quit started a batch")
		return nil
	})
	m.SetDispatchCheck(func(project.ID, Harness) (string, string) { return "/fixture", "" })
	m.SetSkillInstalled(func(Harness, string) bool { return true })
	m.SetLaunchProfile(func(id project.ID, h Harness, phase tracking.Phase) string {
		equal(t, id, owner)
		equal(t, h, m.harnessFor(m.saved.flow, tracking.PhaseBacklog))
		equal(t, phase, tracking.PhaseBacklog)
		return "opus · effort high · plan mode · +2 dirs"
	})

	key(m, tea.KeyDown, tea.ModShift)
	key(m, 's', 0)
	review := visible(m)
	for _, want := range []string{"Review 2 cards", "opus · effort high · plan mode · +2 dirs", "second · revision 2 · Second card"} {
		if !strings.Contains(review, want) {
			t.Errorf("batch confirmation is missing %q:\n%s", want, review)
		}
	}
	m.Update(tea.WindowSizeMsg{Width: 40, Height: 7})
	contains(t, visible(m), "q Quit")
	if key(m, tea.KeyEnter, 0) != nil {
		t.Error("Enter submitted a review hidden by the terminal size warning")
	}
	cmd := key(m, 'q', 0)
	if cmd == nil {
		t.Fatal("advertised q shortcut did not quit")
	}
	if msg := cmd(); msg != (tea.QuitMsg{}) {
		t.Fatalf("q returned %T, want tea.QuitMsg", msg)
	}
}

// rangeBoard is a Backlog tab with three running cards, newest first, a
// range of the first two and a batch launcher ready to review them.
func rangeBoard(t *testing.T) (*Model, *phaseReader) {
	t.Helper()
	r := newPhaseReader()
	r.cards[tracking.PhaseBacklog] = []tracking.OverviewCard{
		{TaskID: "task-r1", Title: "Run one", Revision: 1, Status: tracking.StatusRunning, UpdatedAt: boardAt.Add(-time.Minute)},
		{TaskID: "task-r2", Title: "Run two", Revision: 2, Status: tracking.StatusRunning, UpdatedAt: boardAt.Add(-3 * time.Minute)},
		{TaskID: "task-r3", Title: "Run three", Revision: 3, Status: tracking.StatusRunning, UpdatedAt: boardAt.Add(-5 * time.Minute)},
	}
	m := New(t.Context(), r, owner, false)
	m.selection.phase = 1
	m.width, m.height = 130, 26
	apply(m, m.load())
	m.saved.flow = tracking.FlowView{Definition: flow.Definition{Phases: []flow.Phase{
		{Name: string(tracking.PhaseBacklog), Skills: map[string]string{"alpha": "alpha/SKILL.md"}},
	}}}
	m.SetSessions(&fakeSessions{}, "")
	m.SetBatchLauncher(func(context.Context, []Dispatch) []string { return nil })
	m.SetDispatchCheck(func(project.ID, Harness) (string, string) { return "/fixture", "" })
	m.SetSkillInstalled(func(Harness, string) bool { return true })
	key(m, tea.KeyDown, tea.ModShift)
	equal(t, len(m.cardRange), 2)
	key(m, 's', 0)
	contains(t, visible(m), "Review 2 cards")
	return m, r
}

// Task 83 correction: a range survives a refresh that reorders cards
// around it. Its cards are still shown, unchanged and in the same order,
// so an update to a card outside the range neither clears it nor
// discards the batch review. Extending the range still runs from the
// anchor to the cursor through every visible card between them.
func TestPhaseRangeSurvivesAReorderAroundIt(t *testing.T) {
	m, r := rangeBoard(t)
	r.cards[tracking.PhaseBacklog][2].UpdatedAt = boardAt.Add(-2 * time.Minute)
	apply(m, m.load())
	equal(t, len(m.cardRange), 2)
	equal(t, m.rangeAnchor, tracking.TaskID("task-r1"))
	equal(t, m.card, tracking.TaskID("task-r2"))
	contains(t, visible(m), "Review 2 cards")
	contains(t, visible(m), "task-r1 · revision 1 · Run one")
	contains(t, visible(m), "task-r2 · revision 2 · Run two")
	lacks(t, visible(m), "Selection changed")
	key(m, tea.KeyEscape, 0)
	equal(t, len(m.cardRange), 2)

	// The board marks the range cards and not the card between them; the
	// selected one sits on the band, whose accent takes the marker's cell.
	rows := plainLines(t, m)
	row := func(id string) string {
		t.Helper()
		i := slices.IndexFunc(rows, func(s string) bool { return strings.Contains(s, id) })
		if i < 0 {
			t.Fatalf("no row for %s in\n%s", id, strings.Join(rows, "\n"))
		}
		return string([]rune(rows[i])[:2])
	}
	equal(t, row("task-r1"), "✓ ")
	equal(t, row("task-r3"), "  ")
	equal(t, row("task-r2"), "▌ ")
	equal(t, slices.IndexFunc(rows, func(s string) bool { return strings.Contains(s, "task-r3") }) < slices.IndexFunc(rows, func(s string) bool { return strings.Contains(s, "task-r2") }), true)

	// Shrinking from r2 lands on r3, now between the anchor and the cursor.
	key(m, tea.KeyUp, tea.ModShift)
	equal(t, m.card, tracking.TaskID("task-r3"))
	equal(t, len(m.cardRange), 2)
	equal(t, m.cardRange[1].TaskID, tracking.TaskID("task-r3"))
}

// A card of the range that changed revision still clears the range and
// the review, as a card that left the page does.
func TestPhaseRangeClearsWhenOneOfItsCardsChanges(t *testing.T) {
	m, r := rangeBoard(t)
	r.cards[tracking.PhaseBacklog][1].Revision++
	apply(m, m.load())
	equal(t, len(m.cardRange), 0)
	contains(t, visible(m), "Selection changed. No sessions started.")
	key(m, tea.KeyEscape, 0)

	m, r = rangeBoard(t)
	r.cards[tracking.PhaseBacklog] = r.cards[tracking.PhaseBacklog][1:]
	apply(m, m.load())
	equal(t, len(m.cardRange), 0)
	contains(t, visible(m), "Selection changed. No sessions started.")
}
