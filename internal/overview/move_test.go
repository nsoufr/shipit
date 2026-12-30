package overview

import (
	"errors"
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/contribyard/shipit/internal/flow"
	"github.com/contribyard/shipit/internal/tracking"
)

// movableKeys is the strip's Keys row of a card the client can move.
const movableKeys = "Keys      ⏎ open task   g move   ⇧F search   i inbox   p project   ? all keys   q quit"

const pickerKeys = "⏎ move   ← → phase   ↑ ↓ 1–6 status   n note   esc cancel"

// send presses a key that sends a move and applies the daemon's reply.
func send(t *testing.T, m *Model, code rune) {
	t.Helper()
	cmd := key(m, code, 0)
	if cmd == nil {
		t.Fatalf("%q sent nothing", code)
	}
	feed(m, settle(cmd))
}

// lastMove is the latest card move the fixture received.
func lastMove(t *testing.T, c *triggerClient, writes int) write {
	t.Helper()
	if len(c.writes) != writes {
		t.Fatalf("%d writes, want %d: %+v", len(c.writes), writes, c.writes)
	}
	return c.writes[writes-1]
}

// overviewMoves opens the Overview tab of the trigger fixture with the
// given cards and the first one selected.
func overviewMoves(t *testing.T, cards ...boardCard) (*Model, *triggerClient) {
	t.Helper()
	m, c := triggerBoard(t, 120, PaletteANSI16)
	m.selection.phase = 0
	m.save(loaded{location: m.selection, all: cards, flow: triggerFlow(), board: tracking.OverviewSnapshot{
		OverviewRequest: tracking.OverviewRequest{ProjectID: owner}, Name: "Fixture project", At: boardAt}})
	m.focus(stop{cards[0].TaskID, cards[0].phase, cards[0].Status})
	return m, c
}

func brokenCard(phase tracking.Phase) boardCard {
	return boardCard{tracking.OverviewCard{TaskID: brokenID, Revision: 7, Title: "Broken build", Status: tracking.StatusFailed, Phase: phase}, phase}
}

func TestMovePickerOpensOnTheCardsPosition(t *testing.T) {
	m, c := triggerBoard(t, 120, PaletteANSI16)
	hasLine(t, m, movableKeys)
	if key(m, 'g', 0) != nil || len(m.details) != 0 {
		t.Fatal("g opened the task or sent a request")
	}
	for _, want := range []string{
		"Move Broken build f1e2d3c4",
		"Phase     Backlog   Shaping   Build now   QA   Ship   TAD",
		"Status      [1] ○ Queued",
		"            [2] ◐ Running",
		"            [3] ◆ Waiting for user",
		"            [4] ■ Blocked",
		"          › [5] ✕ Failed · now",
		"            [6] ✓ Complete",
		"Note      none   n adds one",
		"Build · Failed · pick another phase or status",
		"Nothing starts: only queued cards are picked up",
		pickerKeys,
		"Keys      ⏎ move   esc cancel   ? all keys",
	} {
		hasLine(t, m, want)
	}
	// The header, the tabs, the metrics and the strip stay; the rows go.
	_, plain := screen(t, m)
	contains(t, plain[0], "Shipit  /  Fixture project")
	contains(t, strings.Join(plain, "\n"), "Task      f1e2d3c4 · Build · Failed · rev 7")
	lacks(t, strings.Join(plain, "\n"), "Busy build")
	styled := m.View().Content
	contains(t, styled, paint("Move Broken build", sgrBold)+paint(" f1e2d3c4", sgrFaint))
	contains(t, styled, paint("Phase", sgrFaint)+"     "+paint("Backlog", sgrFaint)+"   Shaping  "+
		paint(" Build ", sgrReverse, sgrMagenta, sgrBold)+paint("now", sgrFaint)+"   QA   Ship   TAD")
	contains(t, styled, paint("Status    ", sgrFaint)+"  "+m.tint("[1]", toneDim, sgrBold)+" "+paint("○", sgrFaint)+" Queued")
	contains(t, styled, m.tint("›", toneAccent)+" "+m.tint("[5]", toneAccent, sgrBold)+" "+paint("✕", sgrRed)+" "+
		paint("Failed", sgrBold)+paint(" · now", sgrFaint))
	contains(t, styled, paint("Note      ", sgrFaint)+paint("none", sgrFaint)+"   "+paint("n", sgrBold)+" "+paint("adds one", sgrFaint))
	contains(t, styled, paint("Build · Failed · pick another phase or status", sgrFaint))
	contains(t, styled, paint("Nothing starts: only queued cards are picked up", sgrFaint))
	contains(t, styled, paint("⏎", sgrBold)+" "+paint("move", sgrFaint)+"   "+paint("← →", sgrBold)+" "+paint("phase", sgrFaint))
	assertOnlyStyles(t, styled)

	// Enter on the card's own position changes nothing and keeps the picker.
	if key(m, tea.KeyEnter, 0) != nil || len(c.writes) != 0 {
		t.Fatalf("Enter moved a card to where it is: %+v", c.writes)
	}
	hasLine(t, m, pickerKeys)
	if key(m, tea.KeyEscape, 0) != nil || len(c.writes) != 0 {
		t.Fatal("Esc moved the card")
	}
	lacks(t, visible(m), "Move Broken build")
	hasLine(t, m, movableKeys)
	contains(t, visible(m), "Busy build")
	// q quits from the picker as it does from the menus.
	key(m, 'g', 0)
	quits(t, key(m, 'q', 0))
}

func TestMovePickerPhaseChangePreselectsQueued(t *testing.T) {
	m, c := triggerBoard(t, 120, PaletteANSI16)
	m.saved.flow.Definition.Phases[4].Statuses = []string{"em_revisao", "review-other"}
	m.saved.flow.Definition.Phases[5].Statuses = []string{}
	key(m, 'g', 0)
	key(m, tea.KeyRight, 0)
	hasLine(t, m, "Phase     Backlog   Shaping   Build now   QA   Ship   TAD")
	contains(t, m.View().Content, "Build"+paint(" now", sgrFaint)+"  "+paint(" QA ", sgrReverse, sgrMagenta, sgrBold)+"  Ship")
	hasLine(t, m, "Status    › [1] ○ Queued")
	hasLine(t, m, "            [5] ✕ Failed")
	hasLine(t, m, "Build · Failed  →  QA · Queued")
	contains(t, m.View().Content, paint("Build · Failed  →  ", sgrFaint)+paint("QA · Queued", sgrBold))
	hasLine(t, m, "QA has no autopilot · nothing starts by itself")

	// A phase without queued opens on its first status.
	key(m, tea.KeyRight, 0)
	hasLine(t, m, "Status    › [1] ○ em_revisao")
	hasLine(t, m, "            [2] ○ review-other")
	hasLine(t, m, "Build · Failed  →  Ship · em_revisao")
	hasLine(t, m, "Nothing starts: only queued cards are picked up")
	hasLine(t, m, "⏎ move   ← → phase   ↑ ↓ 1–2 status   n note   esc cancel")

	// A phase that declares an empty list offers the built-in statuses, and
	// the row stops at its last phase without losing the chosen status.
	key(m, tea.KeyRight, 0)
	hasLine(t, m, "Status    › [1] ○ Queued")
	key(m, '3', 0)
	key(m, tea.KeyRight, 0)
	hasLine(t, m, "Build · Failed  →  TAD · Waiting for user")

	// Back on the card's own phase the choice returns to the card's status.
	for range 3 {
		key(m, tea.KeyLeft, 0)
	}
	hasLine(t, m, "          › [5] ✕ Failed · now")
	hasLine(t, m, "Build · Failed · pick another phase or status")
	for range 5 {
		key(m, tea.KeyLeft, 0)
	}
	hasLine(t, m, "Build · Failed  →  Backlog · Queued")
	contains(t, m.View().Content, paint("Phase", sgrFaint)+"    "+paint(" Backlog ", sgrReverse, sgrMagenta, sgrBold)+"  Shaping   Build"+paint(" now", sgrFaint))
	equal(t, len(c.writes), 0)
}

func TestMovePickerDigitsAndArrowsChooseWithoutMoving(t *testing.T) {
	m, c := triggerBoard(t, 120, PaletteANSI16)
	key(m, 'g', 0)
	if key(m, '2', 0) != nil {
		t.Fatal("a digit sent a request")
	}
	hasLine(t, m, "          › [2] ◐ Running")
	hasLine(t, m, "            [5] ✕ Failed · now")
	hasLine(t, m, "Build · Failed  →  Build · Running")
	key(m, '9', 0)
	key(m, '0', 0)
	hasLine(t, m, "          › [2] ◐ Running")
	key(m, tea.KeyUp, 0)
	hasLine(t, m, "Status    › [1] ○ Queued")
	hasLine(t, m, "Build autopilot is on · waits for autopilot order")
	key(m, tea.KeyUp, 0)
	hasLine(t, m, "Status    › [1] ○ Queued")
	for range 9 {
		key(m, tea.KeyDown, 0)
	}
	hasLine(t, m, "          › [6] ✓ Complete")
	// Keys of the board do nothing while the picker is open.
	for _, code := range []rune{'s', 'i', 'm', 'u', 'g', tea.KeyTab, tea.KeySpace} {
		if key(m, code, 0) != nil {
			t.Fatalf("%q acted behind the picker", code)
		}
	}
	hasLine(t, m, "          › [6] ✓ Complete")
	equal(t, len(c.writes), 0)
	equal(t, len(m.details), 0)
}

func TestMovePickerEnterSendsTheFencedMove(t *testing.T) {
	m, c := triggerBoard(t, 120, PaletteANSI16)
	key(m, 'g', 0)
	key(m, tea.KeyRight, 0)
	cmd := key(m, tea.KeyEnter, 0)
	if cmd == nil {
		t.Fatal("Enter did not move the card")
	}
	// The picker closes at once, and g waits for the reply.
	lacks(t, visible(m), "Move Broken build")
	hasLine(t, m, boardKeys("open task"))
	if key(m, 'g', 0) != nil {
		t.Fatal("g sent a request while a move was pending")
	}
	lacks(t, visible(m), "Move Broken build")
	feed(m, settle(cmd))
	got := lastMove(t, c, 1)
	want := tracking.CardUpdate{Phase: tracking.PhaseQA, Status: tracking.StatusQueued, Actor: "overview", Summary: "Moved from the overview."}
	if got.at.owner != owner || got.at.task != brokenID || got.revision != 7 || *got.move != want {
		t.Fatalf("move = %+v (%+v), want %+v at revision 7", got, got.move, want)
	}
	hasLine(t, m, "✓ Moved to QA · Queued · Broken build   u undo")
	contains(t, m.View().Content, paint("✓ Moved to QA · Queued", sgrGreen)+paint(" · Broken build", sgrFaint)+"   "+
		paint("u", sgrBold)+" "+paint("undo", sgrFaint))
	if !m.inFlight {
		t.Fatal("the board did not reload after the move")
	}
	hasLine(t, m, movableKeys)
	// The line outlives refresh ticks.
	m.Update(refreshTick{})
	contains(t, visible(m), "✓ Moved to QA · Queued")
	key(m, 'g', 0)
	lacks(t, visible(m), "✓ Moved to QA")
	hasLine(t, m, pickerKeys)
}

func TestMovePickerTruncatesALongTitleOnTheResultLine(t *testing.T) {
	card := brokenCard(tracking.PhaseBuild)
	card.Title = strings.Repeat("long title ", 8)
	m, _ := overviewMoves(t, card)
	key(m, 'g', 0)
	hasLine(t, m, "Move "+card.Title[:59]+"… f1e2d3c4")
	key(m, '6', 0)
	send(t, m, tea.KeyEnter)
	hasLine(t, m, "✓ Moved to Build · Complete · "+card.Title[:39]+"…   u undo")
}

func TestMovePickerNote(t *testing.T) {
	m, c := triggerBoard(t, 120, PaletteANSI16)
	// A paste outside the note is not text.
	key(m, 'g', 0)
	m.Update(tea.PasteMsg{Content: "ignored"})
	key(m, tea.KeyRight, 0)
	key(m, 'n', 0)
	if m.View().DisableBracketedPasteMode {
		t.Fatal("a paste would reach the note as key presses")
	}
	enterText(m, " see 42?q")
	equal(t, m.help, false)
	hasLine(t, m, "Note      >  see 42?q")
	contains(t, m.View().Content, paint("Note      ", sgrFaint)+">  see 42?q"+paint(" ", sgrReverse))
	hasLine(t, m, "⏎ move with this note   esc back to the picker")
	hasLine(t, m, "Keys      ⏎ move   esc back")
	lacks(t, visible(m), "^U")
	lacks(t, visible(m), "all keys")
	// Phase and status keys are text or nothing while the note is edited.
	key(m, tea.KeyLeft, 0)
	key(m, tea.KeyDown, 0)
	hasLine(t, m, "Build · Failed  →  QA · Queued")

	// Esc returns to the picker and keeps the text.
	key(m, tea.KeyEscape, 0)
	hasLine(t, m, "Note      see 42?q")
	hasLine(t, m, pickerKeys)
	// The open picker keeps bracketed paste, so a paste outside the note
	// stays one message and is never read as keys.
	if m.View().DisableBracketedPasteMode {
		t.Fatal("a paste would reach the open picker as key presses")
	}
	m.Update(tea.PasteMsg{Content: "ignored"})
	hasLine(t, m, "Note      see 42?q")
	key(m, 'n', 0)
	enterText(m, "é")
	hasLine(t, m, "Note      >  see 42?qé")
	key(m, tea.KeyBackspace, 0)
	key(m, tea.KeyBackspace, 0)
	hasLine(t, m, "Note      >  see 42?")
	m.Update(tea.PasteMsg{Content: " pasted\ntext"})
	hasLine(t, m, "Note      >  see 42? pastedtext")

	// Ctrl+U clears the note and nothing advertises it.
	key(m, 'u', tea.ModCtrl)
	hasLine(t, m, "Note      >")
	key(m, tea.KeyBackspace, 0)
	key(m, tea.KeyEscape, 0)
	hasLine(t, m, "Note      none   n adds one")
	equal(t, len(c.writes), 0)

	// Enter moves with the trimmed note as the summary.
	key(m, 'n', 0)
	enterText(m, "  Answered in the comment: SHA-256  ")
	send(t, m, tea.KeyEnter)
	got := lastMove(t, c, 1)
	want := tracking.CardUpdate{Phase: tracking.PhaseQA, Status: tracking.StatusQueued, Actor: "overview", Summary: "Answered in the comment: SHA-256"}
	if got.revision != 7 || *got.move != want {
		t.Fatalf("move with a note = %+v at %d, want %+v", got.move, got.revision, want)
	}
	hasLine(t, m, "✓ Moved to QA · Queued · Broken build   u undo")

	// A note of spaces is no note, and Enter in the note does not move a
	// card to where it is.
	m.focus(stop{brokenID, tracking.PhaseBuild, tracking.StatusFailed})
	key(m, 'g', 0)
	key(m, 'n', 0)
	enterText(m, "   ")
	if key(m, tea.KeyEnter, 0) != nil {
		t.Fatal("Enter in the note moved a card to where it is")
	}
	key(m, tea.KeyEscape, 0)
	hasLine(t, m, "Note      none   n adds one")
	key(m, '1', 0)
	send(t, m, tea.KeyEnter)
	equal(t, lastMove(t, c, 2).move.Summary, "Moved from the overview.")
}

func TestMovePickerNoteKeepsTheSummaryLimit(t *testing.T) {
	m, c := triggerBoard(t, 100, PaletteANSI16)
	key(m, 'g', 0)
	key(m, '1', 0)
	key(m, 'n', 0)
	m.Update(tea.PasteMsg{Content: strings.Repeat("a", 4088) + "tail-€€"})
	// The cursor stays visible at the end of a note wider than the row.
	hasLine(t, m, "Note      > …"+strings.Repeat("a", 80)+"tail-€")
	key(m, tea.KeyEscape, 0)
	hasLine(t, m, "Note      "+strings.Repeat("a", 89)+"…")
	send(t, m, tea.KeyEnter)
	// 4088 a, "tail-" and one three-byte € fill tracking's 4096-byte summary
	// limit, which is not exported; the second € no longer fits.
	got := *lastMove(t, c, 1).move
	if len(got.Summary) != 4096 || !strings.HasSuffix(got.Summary, "atail-€") || !got.Valid(false) {
		t.Fatalf("summary of %d bytes, valid %t", len(got.Summary), got.Valid(false))
	}
	got.Summary += "a"
	if got.Valid(false) {
		t.Fatal("tracking accepts a longer summary than the note limit")
	}
}

func TestMovePickerSaysWhatAutopilotDoes(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*tracking.FlowView)
		keys   []rune
		want   string
	}{
		{"on", func(*tracking.FlowView) {}, []rune{'1'}, "Build autopilot is on · waits for autopilot order"},
		{"off", func(v *tracking.FlowView) { v.Autopilots["build"] = tracking.AutopilotState{Revision: 3} }, []rune{'1'},
			"Build autopilot is off · nothing starts by itself"},
		{"paused", func(v *tracking.FlowView) { v.ExecutionPaused = true }, []rune{'1'},
			"Build autopilot is paused · nothing starts by itself"},
		{"undeclared", func(v *tracking.FlowView) { v.Definition.Phases[2].Autopilot = nil }, []rune{'1'},
			"Build has no autopilot · nothing starts by itself"},
		{"no state", func(v *tracking.FlowView) { v.Autopilots = nil }, []rune{'1'},
			"Build has no autopilot · nothing starts by itself"},
		{"other phase", func(*tracking.FlowView) {}, []rune{tea.KeyRight}, "QA has no autopilot · nothing starts by itself"},
		{"not queued", func(*tracking.FlowView) {}, []rune{'2'}, "Nothing starts: only queued cards are picked up"},
		{"not queued elsewhere", func(*tracking.FlowView) {}, []rune{tea.KeyRight, '6'}, "Nothing starts: only queued cards are picked up"},
	} {
		m, _ := triggerBoard(t, 120, PaletteANSI16)
		tc.change(&m.saved.flow)
		key(m, 'g', 0)
		for _, code := range tc.keys {
			key(m, code, 0)
		}
		lines := plainLines(t, m)
		i := slices.IndexFunc(lines, func(line string) bool { return strings.Contains(line, "  →  ") })
		if i < 0 || strings.TrimRight(lines[i+1], " ") != tc.want {
			t.Fatalf("%s: line under the move = %q, want %q", tc.name, lines, tc.want)
		}
		contains(t, m.View().Content, paint(tc.want, sgrFaint))
	}
}

func TestMoveUndoGoesBackAtTheReceiptRevision(t *testing.T) {
	m, c := triggerBoard(t, 120, PaletteANSI16)
	if key(m, 'u', 0) != nil {
		t.Fatal("u acted without a move")
	}
	key(m, 'g', 0)
	key(m, tea.KeyRight, 0)
	key(m, '3', 0)
	send(t, m, tea.KeyEnter)
	hasLine(t, m, "✓ Moved to QA · Waiting for user · Broken build   u undo")
	m.inFlight = false
	cmd := key(m, 'u', 0)
	if cmd == nil {
		t.Fatal("u did not undo the move")
	}
	if key(m, 'g', 0) != nil || key(m, 'u', 0) != nil {
		t.Fatal("a key sent a request while the undo was pending")
	}
	lacks(t, visible(m), "Move Broken build")
	feed(m, settle(cmd))
	got := lastMove(t, c, 2)
	want := tracking.CardUpdate{Phase: tracking.PhaseBuild, Status: tracking.StatusFailed, Actor: "overview", Summary: "Undo the move from the overview."}
	if got.at.owner != owner || got.at.task != brokenID || got.revision != 8 || *got.move != want {
		t.Fatalf("undo = %+v (%+v), want %+v at the receipt's revision 8", got, got.move, want)
	}
	// The undo's own line offers no further undo.
	hasLine(t, m, "✓ Moved to Build · Failed · Broken build")
	contains(t, m.View().Content, paint("✓ Moved to Build · Failed", sgrGreen)+paint(" · Broken build", sgrFaint))
	if !m.inFlight {
		t.Fatal("the board did not reload after the undo")
	}
	if key(m, 'u', 0) != nil || len(c.writes) != 2 {
		t.Fatal("u undid an undo")
	}
}

func TestMoveUndoIsOfferedOnlyUntilTheNextKey(t *testing.T) {
	m, c := triggerBoard(t, 120, PaletteANSI16)
	key(m, 'g', 0)
	key(m, tea.KeyRight, 0)
	send(t, m, tea.KeyEnter)
	contains(t, visible(m), "u undo")
	key(m, tea.KeyDown, 0)
	lacks(t, visible(m), "Moved to QA")
	if key(m, 'u', 0) != nil || len(c.writes) != 1 {
		t.Fatal("u undid a move after another key")
	}

	// A card that changed in between is refused by the revision check.
	m, c = triggerBoard(t, 120, PaletteANSI16)
	key(m, 'g', 0)
	key(m, tea.KeyRight, 0)
	send(t, m, tea.KeyEnter)
	c.writeErr = tracking.ErrConflict
	send(t, m, 'u')
	equal(t, lastMove(t, c, 2).revision, 8)
	const conflict = "✕ Subject changed or was removed. Review refreshed evidence and choose again."
	hasLine(t, m, conflict)
	contains(t, m.View().Content, paint(conflict, sgrRed))
	if key(m, 'u', 0) != nil || len(c.writes) != 2 {
		t.Fatal("u retried a refused undo")
	}

	// The offer does not reach a view that took the keys meanwhile: the
	// keys overlay, a menu, the search input or an open task.
	for _, open := range []func(*Model){
		func(m *Model) { m.Update(tea.KeyPressMsg{Code: '?', Text: "?"}) },
		func(m *Model) { shiftR(m) },
		func(m *Model) { shiftF(m) },
		func(m *Model) { apply(m, m.openDetail(detailLocation{owner: owner, task: brokenID})) },
	} {
		m, c = triggerBoard(t, 120, PaletteANSI16)
		c.value.ID = brokenID
		key(m, 'g', 0)
		key(m, tea.KeyRight, 0)
		cmd := key(m, tea.KeyEnter, 0)
		open(m)
		feed(m, settle(cmd))
		lacks(t, visible(m), "u undo")
		m.Update(tea.KeyPressMsg{Code: 'u', Text: "u"})
		equal(t, len(c.writes), 1)
	}
}

func TestMoveFailureShowsTheOutcomeAndReloads(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{
		{tracking.ErrConflict, "✕ Subject changed or was removed. Review refreshed evidence and choose again."},
		{errors.New("denied"), "✕ Action denied or failed. Review current evidence and CLI status."},
	} {
		m, c := triggerBoard(t, 120, PaletteANSI16)
		c.writeErr = tc.err
		key(m, 'g', 0)
		key(m, '1', 0)
		send(t, m, tea.KeyEnter)
		hasLine(t, m, tc.want)
		contains(t, m.View().Content, paint(tc.want, sgrRed))
		lacks(t, visible(m), "Move Broken build")
		if !m.inFlight {
			t.Fatal("the board did not reload after a failed move")
		}
		if key(m, 'u', 0) != nil || len(c.writes) != 1 {
			t.Fatal("u undid a move that failed")
		}
	}
}

func TestMoveReplyForAnotherProjectIsIgnored(t *testing.T) {
	m, _ := triggerBoard(t, 120, PaletteANSI16)
	key(m, 'g', 0)
	key(m, tea.KeyRight, 0)
	cmd := key(m, tea.KeyEnter, 0)
	m.selection.owner = "another-project"
	if next := feed(m, settle(cmd)); m.result != "" || m.inFlight {
		t.Fatalf("a reply for another project showed %q or reloaded (%v)", m.result, next)
	}
	m.selection.owner = owner
	key(m, 'g', 0)
	hasLine(t, m, pickerKeys)
}

func TestMoveReplyRefreshesAnOpenTask(t *testing.T) {
	m, c := triggerBoard(t, 120, PaletteANSI16)
	c.value.ID = brokenID
	key(m, 'g', 0)
	key(m, tea.KeyRight, 0)
	cmd := key(m, tea.KeyEnter, 0)
	apply(m, key(m, tea.KeyEnter, 0))
	generation := m.generation
	feed(m, settle(cmd))
	contains(t, visible(m), "✓ Moved to QA · Queued · Broken build")
	if m.generation == generation || m.push.refreshing != m.generation {
		t.Fatal("the open task was not refreshed after the move")
	}
}

func TestMoveIsNotOfferedWithoutAMovableCard(t *testing.T) {
	// A collapsed status header has the focus.
	m, _ := triggerBoard(t, 120, PaletteANSI16)
	space(m)
	hasLine(t, m, boardKeys("expand"))
	key(m, 'g', 0)
	lacks(t, visible(m), "Move Broken build")

	// A stale board offers no move and says why when g is pressed.
	m, _ = triggerBoard(t, 120, PaletteANSI16)
	m.loadErr = errors.New("unavailable")
	hasLine(t, m, staleKeys)
	key(m, 'g', 0)
	lacks(t, visible(m), "Move Broken build")
	hasLine(t, m, "Task      Snapshot unavailable · g needs a live board · r retries")

	// A board that has not loaded.
	m, _ = triggerBoard(t, 120, PaletteANSI16)
	m.hasData = false
	key(m, 'g', 0)
	lacks(t, visible(m), "Move Broken build")

	// A client that cannot move cards.
	m = desktopBoard(t, boardSnapshot())
	hasLine(t, m, boardKeys("open task"))
	if key(m, 'g', 0) != nil || len(m.details) != 0 {
		t.Fatal("g acted for a client that cannot move cards")
	}
	lacks(t, visible(m), "Move Queue one")
}

func TestMoveKeepsTheCardSelectedOnTheOverviewTab(t *testing.T) {
	other := boardCard{tracking.OverviewCard{TaskID: "other-card", Revision: 1, Title: "Other", Status: tracking.StatusQueued, Phase: tracking.PhaseQA}, tracking.PhaseQA}
	m, c := overviewMoves(t, brokenCard(tracking.PhaseBuild), other)
	key(m, 'g', 0)
	hasLine(t, m, "Phase     Backlog   Shaping   Build now   QA   Ship   TAD")
	key(m, tea.KeyRight, 0)
	send(t, m, tea.KeyEnter)
	equal(t, lastMove(t, c, 1).move.Phase, tracking.PhaseQA)
	equal(t, selection(m), string(brokenID)+"/qa")
	m.inFlight = false
	moved := brokenCard(tracking.PhaseQA)
	moved.Status, moved.Revision = tracking.StatusQueued, 8
	m.Update(loaded{location: m.selection, all: []boardCard{moved, other}, flow: triggerFlow(),
		board: tracking.OverviewSnapshot{OverviewRequest: tracking.OverviewRequest{ProjectID: owner}, Name: "Fixture project", At: boardAt}})
	equal(t, selection(m), string(brokenID)+"/qa")
	hasLine(t, m, "✓ Moved to QA · Queued · Broken build   u undo")
	contains(t, visible(m), "Task      f1e2d3c4 · QA · Queued · rev 8")
	// The undo brings the selection back with the card.
	send(t, m, 'u')
	equal(t, selection(m), string(brokenID)+"/build")

	// A move of a card that is no longer the selected one leaves the
	// selection alone.
	m, _ = overviewMoves(t, brokenCard(tracking.PhaseBuild), other)
	key(m, 'g', 0)
	key(m, tea.KeyRight, 0)
	cmd := key(m, tea.KeyEnter, 0)
	key(m, tea.KeyDown, 0)
	feed(m, settle(cmd))
	equal(t, selection(m), "other-card/qa")
}

func TestMovePickerWorksOnTheSelectedSearchMatch(t *testing.T) {
	m, c := triggerBoard(t, 120, PaletteANSI16)
	shiftF(m)
	typeText(t, m, "busy g")
	hasLine(t, m, "no cards match “busy g”")
	key(m, tea.KeyBackspace, 0)
	key(m, tea.KeyBackspace, 0)
	key(m, tea.KeyEnter, 0)
	key(m, 'g', 0)
	hasLine(t, m, "Move Busy build busy-car")
	hasLine(t, m, "          › [2] ◐ Running · now")
	equal(t, m.query, "busy")
	contains(t, visible(m), "/ busy  1 of 3 in Build")
	key(m, '1', 0)
	send(t, m, tea.KeyEnter)
	got := lastMove(t, c, 1)
	if got.at.task != "busy-card-1" || got.revision != 2 || got.move.Status != tracking.StatusQueued {
		t.Fatalf("moved %+v (%+v), want the search match", got, got.move)
	}
	equal(t, m.query, "busy")
}

func TestMovePickerLeavesAPhaseTheFlowNoLongerHas(t *testing.T) {
	m, c := overviewMoves(t, brokenCard("legacy"))
	key(m, 'g', 0)
	hasLine(t, m, "Phase     legacy now   Backlog   Shaping   Build   QA   Ship   TAD")
	contains(t, m.View().Content, paint("Phase", sgrFaint)+"    "+paint(" legacy ", sgrReverse, sgrFaint)+paint("now", sgrFaint)+"   "+paint("Backlog", sgrFaint))
	hasLine(t, m, "Status    › [1] ✕ Failed · now")
	lacks(t, visible(m), "[2]")
	hasLine(t, m, "legacy · Failed · pick another phase or status")
	hasLine(t, m, "⏎ move   ← → phase   ↑ ↓ 1 status   n note   esc cancel")
	key(m, tea.KeyDown, 0)
	key(m, '2', 0)
	key(m, tea.KeyLeft, 0)
	if key(m, tea.KeyEnter, 0) != nil || len(c.writes) != 0 {
		t.Fatal("Enter moved a card that stayed in its phase")
	}
	// It can be left, and not chosen again.
	key(m, tea.KeyRight, 0)
	hasLine(t, m, "Phase     legacy now   Backlog   Shaping   Build   QA   Ship   TAD")
	contains(t, m.View().Content, paint("Phase", sgrFaint)+"     "+paint("legacy", sgrFaint)+paint(" now", sgrFaint)+"  "+
		paint(" Backlog ", sgrReverse, sgrMagenta, sgrBold)+"  Shaping")
	hasLine(t, m, "legacy · Failed  →  Backlog · Queued")
	key(m, tea.KeyLeft, 0)
	hasLine(t, m, "legacy · Failed  →  Backlog · Queued")
	send(t, m, tea.KeyEnter)
	got := lastMove(t, c, 1)
	if got.move.Phase != tracking.PhaseBacklog || got.move.Status != tracking.StatusQueued || got.revision != 7 {
		t.Fatalf("move out of a removed phase = %+v (%+v)", got, got.move)
	}
}

func TestMovePickerListsAStatusItsPhaseDoesNotDeclare(t *testing.T) {
	m, c := triggerBoard(t, 120, PaletteANSI16)
	build := &m.saved.flow.Definition.Phases[2]
	build.Statuses = []string{"queued", "em_revisao"}
	build.StatusStyles = map[string]flow.StatusStyle{"em_revisao": {Icon: "◇", Color: "warning"}}
	key(m, 'g', 0)
	hasLine(t, m, "Status    › [1] ✕ Failed · now")
	hasLine(t, m, "            [2] ○ Queued")
	hasLine(t, m, "            [3] ◇ em_revisao")
	contains(t, m.View().Content, m.tint("[3]", toneDim, sgrBold)+" "+paint("◇", sgrYellow)+" em_revisao")
	hasLine(t, m, "⏎ move   ← → phase   ↑ ↓ 1–3 status   n note   esc cancel")
	if key(m, tea.KeyEnter, 0) != nil || len(c.writes) != 0 {
		t.Fatal("Enter moved a card to where it is")
	}
	// The undeclared status is not offered on another phase.
	key(m, tea.KeyRight, 0)
	lacks(t, visible(m), "· now")
	key(m, tea.KeyLeft, 0)
	key(m, '3', 0)
	send(t, m, tea.KeyEnter)
	equal(t, lastMove(t, c, 1).move.Status, "em_revisao")
	hasLine(t, m, "✓ Moved to Build · em_revisao · Broken build   u undo")
}

func TestMovePickerReachesStatusesPastTheNinth(t *testing.T) {
	m, c := triggerBoard(t, 120, PaletteANSI16)
	names := []string{"queued", "s02", "s03", "s04", "s05", "s06", "s07", "s08", "s09", "s10", "s11"}
	m.saved.flow.Definition.Phases[3].Statuses = names
	key(m, 'g', 0)
	key(m, tea.KeyRight, 0)
	hasLine(t, m, "⏎ move   ← → phase   ↑ ↓ 1–9 status   n note   esc cancel")
	hasLine(t, m, "            [9] ○ s09")
	hasLine(t, m, "                ○ s10")
	key(m, '9', 0)
	hasLine(t, m, "          › [9] ○ s09")
	key(m, tea.KeyDown, 0)
	key(m, tea.KeyDown, 0)
	key(m, tea.KeyDown, 0)
	hasLine(t, m, "          ›     ○ s11")
	send(t, m, tea.KeyEnter)
	equal(t, lastMove(t, c, 1).move.Status, "s11")

	// A short terminal scrolls the list to keep the chosen status and the
	// keys visible.
	m, _ = triggerBoard(t, 120, PaletteANSI16)
	m.Update(tea.WindowSizeMsg{Width: 120, Height: 20})
	key(m, 'g', 0)
	hasLine(t, m, "Status      [1] ○ Queued")
	hasLine(t, m, "          › [5] ✕ Failed · now")
	lacks(t, visible(m), "[6]")
	hasLine(t, m, pickerKeys)
	key(m, tea.KeyDown, 0)
	hasLine(t, m, "Status      [2] ◐ Running")
	hasLine(t, m, "          › [6] ✓ Complete")
	lacks(t, visible(m), "[1]")
	hasLine(t, m, pickerKeys)
	m.Update(tea.WindowSizeMsg{Width: 120, Height: 16})
	hasLine(t, m, "Status    › [6] ✓ Complete")
	lacks(t, visible(m), "[5]")
	hasLine(t, m, pickerKeys)
}

func TestMovePickerScrollsAWidePhaseRow(t *testing.T) {
	m, _ := triggerBoard(t, 60, PaletteANSI16)
	for _, name := range []string{"review", "staging", "canary", "rollout", "observe", "archive"} {
		m.saved.flow.Definition.Phases = append(m.saved.flow.Definition.Phases, flow.Phase{Name: name})
	}
	row := func() string {
		t.Helper()
		lines := plainLines(t, m)
		i := slices.IndexFunc(lines, func(line string) bool { return strings.HasPrefix(line, "Phase") })
		if i < 0 {
			t.Fatalf("no phase row in %q", lines)
		}
		return strings.TrimRight(lines[i], " ")
	}
	key(m, 'g', 0)
	equal(t, row(), "Phase     Backlog   Shaping   Build now   QA   Ship   ›")
	contains(t, m.View().Content, "Ship   "+paint("›", sgrFaint))
	for range 4 {
		key(m, tea.KeyRight, 0)
	}
	equal(t, row(), "Phase     ‹   Build now   QA   Ship   TAD   review   ›")
	contains(t, m.View().Content, paint("Phase", sgrFaint)+"     "+paint("‹", sgrFaint)+"   Build"+paint(" now", sgrFaint))
	for range 9 {
		key(m, tea.KeyRight, 0)
	}
	equal(t, row(), "Phase     ‹   canary   rollout   observe   archive")
	hasLine(t, m, "Build · Failed  →  archive · Queued")
	for range 5 {
		key(m, tea.KeyLeft, 0)
	}
	equal(t, row(), "Phase     ‹   Build now   QA   Ship   TAD   review   ›")
	for range 4 {
		key(m, tea.KeyLeft, 0)
	}
	equal(t, row(), "Phase     Backlog   Shaping   Build now   QA   Ship   ›")
	for _, line := range plainLines(t, m) {
		if ansi.StringWidth(line) > 60 {
			t.Fatalf("picker row wider than the terminal: %q", line)
		}
	}
}

func TestMovePickerReadsWithoutColour(t *testing.T) {
	m, _ := triggerBoard(t, 120, PaletteNoColor)
	key(m, 'g', 0)
	styled := m.View().Content
	contains(t, styled, paint(" Build ", sgrReverse, sgrBold)+paint("now", sgrFaint))
	contains(t, styled, "› "+paint("[5]", sgrBold)+" ✕ "+paint("Failed", sgrBold)+paint(" · now", sgrFaint))
	hasLine(t, m, "          › [5] ✕ Failed · now")
	colours, params := sgrUse(styled)
	if len(colours) != 0 || slices.ContainsFunc(params, func(p string) bool { return isColour(sgr(p)) }) {
		t.Fatalf("NO_COLOR picker draws colour: %q %q", colours, params)
	}

	// Truecolor puts the chosen phase on the accent and tints the others.
	m, _ = triggerBoard(t, 120, PaletteTrueColor)
	key(m, 'g', 0)
	key(m, tea.KeyRight, 0)
	styled = m.View().Content
	contains(t, styled, paint(" QA ", toneAccent.colour.bg(), keyText.fg(), sgrBold))
	contains(t, styled, paint("Build", phaseTone(tracking.PhaseBuild).colour.fg())+paint(" now", toneDim.colour.fg()))
	contains(t, styled, paint("›", toneAccent.colour.fg())+" "+paint("[1]", sgrBold, toneAccent.colour.fg()))
}

func TestMovePickerUsesTheDefaultFlowWithoutOne(t *testing.T) {
	m, c := triggerBoard(t, 120, PaletteANSI16)
	m.saved.flow = tracking.FlowView{}
	key(m, 'g', 0)
	hasLine(t, m, "Phase     Backlog   Shaping   Build now   QA   Ship   TAD")
	key(m, '1', 0)
	hasLine(t, m, "Build has no autopilot · nothing starts by itself")
	send(t, m, tea.KeyEnter)
	equal(t, lastMove(t, c, 1).move.Phase, tracking.PhaseBuild)
}

func TestTaskMovePickerOpensInTheBox(t *testing.T) {
	m, c := openTriggerDetail(t, 120)
	contains(t, visible(m), "Actions  [a] Move card  [a2] Rename task  [a] More workflow actions")
	contains(t, visible(m), "g moves too · the others ask to confirm")
	if key(m, 'g', 0) != nil {
		t.Fatal("g sent a request")
	}
	rows := detailScreen(m)
	box := slicesWithPrefix(rows, "┌", "└")
	if len(box) != 16 || box[0] != "┌─ Move card "+strings.Repeat("─", 66-5-len("Move card"))+"┐" {
		t.Fatalf("box = %q", box)
	}
	for i, want := range []string{
		"│ Original task",
		"│ task-1 · rev 4",
		"│ Phase     Backlog  Shaping  Build now  QA  Ship  TAD",
		"│ Status      [1] ○ Queued",
		"│             [2] ◐ Running",
		"│             [3] ◆ Waiting for user",
		"│             [4] ■ Blocked",
		"│           › [5] ✕ Failed · now",
		"│             [6] ✓ Complete",
		"│ Note      none   n adds one",
		"│",
		"│ Build · Failed · pick another phase or status",
		"│ Nothing starts: only queued cards are picked up",
		"│ " + pickerKeys,
	} {
		row := box[i+1]
		if ansi.StringWidth(row) != 66 || !strings.HasSuffix(row, " │") || strings.TrimRight(strings.TrimSuffix(row, " │"), " ") != want {
			t.Fatalf("box row %d = %q, want %q", i+1, row, want)
		}
	}
	equal(t, rows[len(rows)-1], "⏎ move   esc cancel   ? all keys")
	raw := m.View().Content
	contains(t, raw, "┌─ "+paint("Move card", sgrBold)+" ")
	contains(t, raw, "│ "+paint("task-1 · rev 4", sgrFaint))
	contains(t, raw, "Shaping "+paint(" Build ", sgrReverse, sgrMagenta, sgrBold)+paint("now", sgrFaint)+"  QA")
	assertOnlyStyles(t, raw)
	if key(m, tea.KeyEnter, 0) != nil || len(c.writes) != 0 {
		t.Fatal("Enter moved the task to where it is")
	}
	key(m, tea.KeyEscape, 0)
	lacks(t, visible(m), "┌─ Move card")
	equal(t, len(m.details), 1)

	// The Move card action opens the same box.
	key(m, 'a', 0)
	contains(t, visible(m), "› [1] Move card")
	key(m, tea.KeyEnter, 0)
	if m.detail().confirmation != nil {
		t.Fatal("Move card kept the action menu")
	}
	equal(t, strings.Join(slicesWithPrefix(detailScreen(m), "┌", "└"), "\n"), strings.Join(box, "\n"))

	// The note is typed in the box, where ? is text.
	key(m, tea.KeyRight, 0)
	key(m, 'n', 0)
	m.Update(tea.PasteMsg{Content: "Ready"})
	enterText(m, "?")
	equal(t, m.help, false)
	contains(t, visible(m), "│ Note      > Ready?")
	contains(t, visible(m), "│ ⏎ move with this note   esc back to the picker")
	rows = detailScreen(m)
	equal(t, rows[len(rows)-1], "⏎ move   esc back")
	cmd := key(m, tea.KeyEnter, 0)
	if cmd == nil {
		t.Fatal("Enter did not move the task")
	}
	lacks(t, visible(m), "┌─ Move card")
	if !m.detail().busy || key(m, 'g', 0) != nil {
		t.Fatal("the task accepted keys while the move was pending")
	}
	reload := apply(m, cmd)
	got := lastMove(t, c, 1)
	want := tracking.CardUpdate{Phase: tracking.PhaseQA, Status: tracking.StatusQueued, Actor: "overview", Summary: "Ready?"}
	if got.at.owner != owner || got.at.task != "task-1" || got.revision != 4 || *got.move != want {
		t.Fatalf("task move = %+v (%+v), want %+v at revision 4", got, got.move, want)
	}
	// The task stays open with the outcome on its output line, and no undo.
	equal(t, len(m.details), 1)
	equal(t, detailScreen(m)[2], "Moved to QA · Queued")
	equal(t, m.result, "")
	if reload == nil {
		t.Fatal("the task did not reload after the move")
	}
	c.value.Phase, c.value.Status, c.value.Revision = tracking.PhaseQA, tracking.StatusQueued, 5
	apply(m, reload)
	if key(m, 'u', 0) != nil || len(c.writes) != 1 {
		t.Fatal("u undid a move made from the task")
	}
	key(m, 'g', 0)
	contains(t, visible(m), "│ task-1 · rev 5")
	contains(t, visible(m), "│ Status    › [1] ○ Queued · now")

	// A refused move shows the usual outcome on the same line.
	c.writeErr = tracking.ErrConflict
	key(m, '4', 0)
	apply(m, key(m, tea.KeyEnter, 0))
	equal(t, detailScreen(m)[2], "Subject changed or was removed. Review refreshed evidence and choose again.")
	equal(t, lastMove(t, c, 2).revision, 5)
}

func TestTaskMovePickerOffersOnlyWhatActionsOffer(t *testing.T) {
	// g opens the picker on the artifact preview, which offers Move card.
	f := newInteractionFixture(t)
	m := New(t.Context(), f, owner, false)
	m.height, m.width = 40, 90
	m.saved.flow = tracking.FlowView{ProjectID: owner, Definition: flow.Default()}
	apply(m, m.openDetail(detailLocation{owner: owner, task: f.value.ID, panel: preview, artifact: f.artifact}))
	key(m, 'g', 0)
	box := slicesWithPrefix(detailScreen(m), "┌─ Move card", "└")
	if len(box) == 0 || ansi.StringWidth(box[0]) != 66 {
		t.Fatalf("no 66-column picker on the preview: %q", detailScreen(m))
	}
	contains(t, visible(m), "│ Phase     Backlog  Shaping now  Build  QA  Ship  TAD")
	key(m, tea.KeyEscape, 0)

	// A narrower terminal uses its whole width, as the decision box does.
	m.width = 60
	key(m, 'g', 0)
	for _, row := range slicesWithPrefix(detailScreen(m), "┌─ Move card", "└") {
		if ansi.StringWidth(row) != 60 {
			t.Fatalf("narrow picker row is not 60 columns: %q", row)
		}
	}
	contains(t, visible(m), "│ Phase     Backlog  Shaping now  Build  QA  Ship  TAD")
	key(m, tea.KeyEscape, 0)

	// It keeps its frame at the smallest size the overview draws.
	m.width, m.height = 20, 8
	key(m, 'g', 0)
	for _, row := range detailScreen(m) {
		if ansi.StringWidth(row) > 20 {
			t.Fatalf("picker row wider than the terminal: %q", row)
		}
	}
	contains(t, visible(m), "┌─ Move card ──────┐")
	key(m, tea.KeyEscape, 0)
	m.width, m.height = 90, 40

	// Tabs that do not offer Move card ignore g, as does a task that is
	// still loading.
	apply(m, m.openDetail(detailLocation{owner: owner, task: f.value.ID, panel: comments}))
	key(m, 'g', 0)
	lacks(t, visible(m), "┌─ Move card")
	m.details = m.details[:1]
	m.detail().loading = true
	key(m, 'g', 0)
	lacks(t, visible(m), "┌─ Move card")

	// A client that cannot move cards has neither the key nor the note.
	m = New(t.Context(), renameOnly{f}, owner, false)
	m.height, m.width = 40, 120
	apply(m, m.openDetail(detailLocation{owner: owner, task: f.value.ID}))
	key(m, 'g', 0)
	lacks(t, visible(m), "Move card")
	lacks(t, visible(m), "g moves too")
	contains(t, visible(m), "Actions  [a] Rename task")
	contains(t, visible(m), "each asks to confirm")
}

// renameOnly hides the embedded daemon client's MoveCard.
type renameOnly struct{ *interactionFixture }

func (renameOnly) MoveCard() {}

// helpLine is one row of the keys overlay.
func helpLine(name, text string) string {
	return name + strings.Repeat(" ", 18-ansi.StringWidth(name)) + text
}

func TestMoveKeysOverlay(t *testing.T) {
	m, _ := triggerBoard(t, 120, PaletteANSI16)
	help := func() string {
		t.Helper()
		m.Update(tea.KeyPressMsg{Code: '?', Text: "?"})
		equal(t, m.help, true)
		text := visible(m)
		m.Update(tea.KeyPressMsg{Code: '?', Text: "?"})
		return text
	}
	board := help()
	contains(t, board, "Keys · Board")
	contains(t, board, helpLine("g", "Move the selected card: pick its phase and status"))
	contains(t, board, helpLine("u", "Right after a move: move the card back"))
	key(m, 'g', 0)
	text := help()
	for _, want := range []string{
		"Keys · Move",
		helpLine("← →", "Previous or next phase"),
		helpLine("↑ ↓", "Previous or next status"),
		helpLine("1–9", "Choose that status without moving the card"),
		helpLine("⏎ Enter", "Move the card, unless it is already there"),
		helpLine("n", "Edit the note; ⏎ moves with it and Esc keeps it"),
		helpLine("Esc", "Close without moving"),
	} {
		contains(t, text, want)
	}
	lacks(t, text, "Ctrl")
	lacks(t, text, "^U")
	// The picker is still open behind the overlay.
	hasLine(t, m, pickerKeys)

	d, _ := openTriggerDetail(t, 120)
	d.Update(tea.KeyPressMsg{Code: '?', Text: "?"})
	contains(t, visible(d), helpLine("g", "Move the card: pick its phase and status"))
	d.Update(tea.KeyPressMsg{Code: '?', Text: "?"})
	key(d, 'g', 0)
	d.Update(tea.KeyPressMsg{Code: '?', Text: "?"})
	contains(t, visible(d), "Keys · Move")
}

func TestMovePickerStaysSaneAtSmallSizes(t *testing.T) {
	board, _ := triggerBoard(t, 120, PaletteANSI16)
	long := flow.Phase{Name: "a-phase-with-a-very-long-name-32"}
	board.saved.flow.Definition.Phases = append(board.saved.flow.Definition.Phases, long)
	task, _ := openTriggerDetail(t, 120)
	task.detail().flow.Definition.Phases = append(task.detail().flow.Definition.Phases, long)
	for _, m := range []*Model{board, task} {
		key(m, 'g', 0)
		for range 6 {
			key(m, tea.KeyRight, 0)
		}
		for _, note := range []string{"", strings.Repeat("a long note ", 30)} {
			if note != "" {
				key(m, 'n', 0)
				m.Update(tea.PasteMsg{Content: note})
			}
			for width := 20; width <= 190; width += 17 {
				for height := 8; height <= 40; height += 4 {
					m.Update(tea.WindowSizeMsg{Width: width, Height: height})
					_, plain := screen(t, m)
					if text := strings.Join(plain, "\n"); width >= 60 && height >= 28 && !strings.Contains(text, "a-phase-with-a-very-long-name-32 · Queued") {
						t.Fatalf("no destination at %dx%d:\n%s", width, height, text)
					}
				}
			}
		}
	}
}

// longTitle is a 40-cell card title.
const longTitle = "A card title that is quite long, really!"

// waitingMove moves the first card of an Overview board of the given width
// to QA · Waiting for user and applies the daemon's reply.
func waitingMove(t *testing.T, width int) (*Model, *triggerClient) {
	t.Helper()
	card := brokenCard(tracking.PhaseBuild)
	card.Title = longTitle
	m, c := overviewMoves(t, card)
	m.Update(tea.WindowSizeMsg{Width: width, Height: 30})
	key(m, 'g', 0)
	key(m, tea.KeyRight, 0)
	key(m, '3', 0)
	send(t, m, tea.KeyEnter)
	m.inFlight = false
	return m, c
}

func TestMoveUndoEndsWhenAnotherReplyReplacesTheLine(t *testing.T) {
	for _, tc := range []struct {
		reply tea.Msg
		want  string
	}{
		{triggerDone{trigger: trigger{kind: requeue, owner: owner, phase: tracking.PhaseBuild, title: "Waiting build"}},
			"✓ Waiting build queued in Build · retry state reset"},
		{cardPinned{owner, errors.New("denied")}, "✕ Action denied or failed. Review current evidence and CLI status."},
	} {
		m, c := triggerBoard(t, 120, PaletteANSI16)
		key(m, 'g', 0)
		key(m, tea.KeyRight, 0)
		send(t, m, tea.KeyEnter)
		hasLine(t, m, "✓ Moved to QA · Queued · Broken build   u undo")
		m.Update(tc.reply)
		hasLine(t, m, tc.want)
		lacks(t, visible(m), "u undo")
		lacks(t, visible(m), "Moved to QA")
		if key(m, 'u', 0) != nil || len(c.writes) != 1 {
			t.Fatalf("u undid a move whose line was replaced: %+v", c.writes)
		}
	}
}

func TestMoveResultLineKeepsTheUndoHintVisible(t *testing.T) {
	const head = "✓ Moved to QA · Waiting for user"
	for _, tc := range []struct {
		width int
		want  string
		undo  bool
	}{
		{120, head + " · " + longTitle + "   u undo", true},
		{80, head + " · " + longTitle[:35] + "…   u undo", true},
		{60, head + " · " + longTitle[:15] + "…   u undo", true},
		// The title leaves with its separator before the hint does.
		{45, head + "   u undo", true},
		{41, head + "   u undo", true},
		// Without room for the hint there is no undo.
		{40, head + " · " + longTitle[:4] + "…", false},
	} {
		m, c := waitingMove(t, tc.width)
		hasLine(t, m, tc.want)
		cmd := key(m, 'u', 0)
		if (cmd != nil) != tc.undo {
			t.Fatalf("at %d columns u undid = %v, want %v", tc.width, cmd != nil, tc.undo)
		}
		feed(m, settle(cmd))
		writes := 1
		if tc.undo {
			writes = 2
		}
		equal(t, len(c.writes), writes)
	}

	// A title that fits is shown whole.
	card := brokenCard(tracking.PhaseBuild)
	m, _ := overviewMoves(t, card)
	m.Update(tea.WindowSizeMsg{Width: 56, Height: 30})
	key(m, 'g', 0)
	key(m, tea.KeyRight, 0)
	key(m, '3', 0)
	send(t, m, tea.KeyEnter)
	hasLine(t, m, head+" · Broken build   u undo")
}

func TestMoveResultLineFitsAgainAfterAResize(t *testing.T) {
	const head = "✓ Moved to QA · Waiting for user"
	// A narrower terminal shortens the title and keeps the undo.
	m, c := waitingMove(t, 120)
	m.Update(tea.WindowSizeMsg{Width: 60, Height: 30})
	hasLine(t, m, head+" · "+longTitle[:15]+"…   u undo")
	send(t, m, 'u')
	equal(t, len(c.writes), 2)

	// A terminal too narrow for the hint withdraws the undo, and widening
	// it again does not bring the undo back.
	m, c = waitingMove(t, 80)
	m.Update(tea.WindowSizeMsg{Width: 40, Height: 30})
	hasLine(t, m, head+" · "+longTitle[:4]+"…")
	m.Update(tea.WindowSizeMsg{Width: 120, Height: 30})
	hasLine(t, m, head+" · "+longTitle)
	if key(m, 'u', 0) != nil || len(c.writes) != 1 {
		t.Fatal("u undid a move whose hint was withdrawn")
	}

	// Another result line is not a move's line.
	m, _ = waitingMove(t, 80)
	m.Update(cardPinned{owner, errors.New("denied")})
	m.Update(tea.WindowSizeMsg{Width: 60, Height: 30})
	hasLine(t, m, "✕ Action denied or failed. Review current evidence and CLI s")
	lacks(t, visible(m), "Moved to")
}

// overviewSnapshot is a reload of the Overview tab with the given cards.
func overviewSnapshot(m *Model, cards ...boardCard) loaded {
	return loaded{location: m.selection, all: cards, flow: triggerFlow(), board: tracking.OverviewSnapshot{
		OverviewRequest: tracking.OverviewRequest{ProjectID: owner}, Name: "Fixture project", At: boardAt}}
}

func TestMoveKeepsTheCardSelectedWhenAStaleSnapshotFollowsTheReply(t *testing.T) {
	other := boardCard{tracking.OverviewCard{TaskID: "other-card", Revision: 1, Title: "Other", Status: tracking.StatusQueued, Phase: tracking.PhaseQA}, tracking.PhaseQA}
	m, _ := overviewMoves(t, brokenCard(tracking.PhaseBuild), other)
	// A reload is in flight when Enter sends the move.
	m.inFlight = true
	key(m, 'g', 0)
	key(m, tea.KeyRight, 0)
	send(t, m, tea.KeyEnter)
	equal(t, selection(m), string(brokenID)+"/qa")
	// It returns the board from before the move after the reply.
	m.Update(overviewSnapshot(m, brokenCard(tracking.PhaseBuild), other))
	equal(t, selection(m), string(brokenID)+"/build")
	hasLine(t, m, movableKeys)
	hasLine(t, m, "✓ Moved to QA · Queued · Broken build   u undo")
	// The reload the reply asked for still happens.
	if !m.inFlight || m.push.dirty {
		t.Fatal("the board was not reloaded after the stale snapshot")
	}
	moved := brokenCard(tracking.PhaseQA)
	moved.Status, moved.Revision = tracking.StatusQueued, 8
	m.Update(overviewSnapshot(m, moved, other))
	equal(t, selection(m), string(brokenID)+"/qa")
	hasLine(t, m, movableKeys)
	contains(t, visible(m), "Task      f1e2d3c4 · QA · Queued · rev 8")
	hasLine(t, m, "✓ Moved to QA · Queued · Broken build   u undo")
	if m.inFlight {
		t.Fatal("the board reloaded again without a change")
	}

	// A failed move reloads after the snapshot in flight too.
	m, c := overviewMoves(t, brokenCard(tracking.PhaseBuild), other)
	c.writeErr = tracking.ErrConflict
	m.inFlight = true
	key(m, 'g', 0)
	key(m, tea.KeyRight, 0)
	send(t, m, tea.KeyEnter)
	m.Update(overviewSnapshot(m, brokenCard(tracking.PhaseBuild), other))
	if !m.inFlight {
		t.Fatal("the board was not reloaded after a refused move")
	}
}

func TestMoveKeepsTheCardSelectedWhenTheSnapshotPrecedesTheReply(t *testing.T) {
	other := boardCard{tracking.OverviewCard{TaskID: "other-card", Revision: 1, Title: "Other", Status: tracking.StatusQueued, Phase: tracking.PhaseQA}, tracking.PhaseQA}
	moved := brokenCard(tracking.PhaseQA)
	moved.Status, moved.Revision = tracking.StatusQueued, 8
	m, _ := overviewMoves(t, brokenCard(tracking.PhaseBuild), other)
	key(m, 'g', 0)
	key(m, tea.KeyRight, 0)
	cmd := key(m, tea.KeyEnter, 0)
	// The push reload shows the moved card before the reply arrives.
	m.Update(overviewSnapshot(m, moved, other))
	equal(t, selection(m), string(brokenID)+"/qa")
	contains(t, visible(m), "Task      f1e2d3c4 · QA · Queued · rev 8")
	feed(m, settle(cmd))
	equal(t, selection(m), string(brokenID)+"/qa")
	hasLine(t, m, movableKeys)
	hasLine(t, m, "✓ Moved to QA · Queued · Broken build   u undo")
	if !m.inFlight {
		t.Fatal("the board did not reload after the move")
	}
	m.Update(overviewSnapshot(m, moved, other))
	equal(t, selection(m), string(brokenID)+"/qa")
	hasLine(t, m, movableKeys)
	contains(t, visible(m), "Task      f1e2d3c4 · QA · Queued · rev 8")

	// A card that arrives in a collapsed status hands the selection to
	// that status header, as a card that stays in its phase does.
	m, _ = overviewMoves(t, brokenCard(tracking.PhaseBuild), other)
	m.collapsed = map[tracking.Status]bool{tracking.StatusQueued: true}
	m.Update(overviewSnapshot(m, moved, other))
	equal(t, selection(m), "/")
	equal(t, m.heading, tracking.StatusQueued)

	// A card that left the board, or a phase tab, has nothing to follow.
	m, _ = overviewMoves(t, brokenCard(tracking.PhaseBuild), other)
	m.Update(overviewSnapshot(m, other))
	equal(t, selection(m), "/")
	m, _ = triggerBoard(t, 120, PaletteANSI16)
	gone := triggerSnapshot()
	gone.Cards = gone.Cards[1:]
	m.Update(loaded{location: m.selection, activePhase: m.selection.phase, board: gone, flow: triggerFlow()})
	equal(t, selection(m), "/")
}

func TestTaskMovePickerWaitsForAPendingBoardMove(t *testing.T) {
	m, c := triggerBoard(t, 120, PaletteANSI16)
	c.value.ID = brokenID
	key(m, 'g', 0)
	key(m, tea.KeyRight, 0)
	cmd := key(m, tea.KeyEnter, 0)
	apply(m, key(m, tea.KeyEnter, 0))
	equal(t, len(m.details), 1)
	if key(m, 'g', 0) != nil || m.move != nil {
		t.Fatal("g opened the picker while a move was pending")
	}
	key(m, 'a', 0)
	contains(t, visible(m), "› [1] Move card")
	if key(m, tea.KeyEnter, 0) != nil || m.move != nil {
		t.Fatal("Move card opened the picker while a move was pending")
	}
	lacks(t, visible(m), "┌─ Move card")
	key(m, tea.KeyEscape, 0)
	// Both open it once the reply arrived.
	feed(m, settle(cmd))
	equal(t, len(c.writes), 1)
	key(m, 'g', 0)
	contains(t, visible(m), "┌─ Move card")
}

func TestPushWaitsForTheMovePickerToClose(t *testing.T) {
	m, _ := triggerBoard(t, 120, PaletteANSI16)
	key(m, 'g', 0)
	m.push.dirty = true
	if key(m, tea.KeyRight, 0) != nil || m.inFlight || !m.push.dirty {
		t.Fatal("a change reloaded the board under the open picker")
	}
	hasLine(t, m, "Build · Failed  →  QA · Queued")
	key(m, tea.KeyEscape, 0)
	if !m.inFlight || m.push.dirty {
		t.Fatal("closing the picker did not start the deferred reload")
	}
}

func TestMovePickerIgnoresAPasteOutsideTheNote(t *testing.T) {
	m, c := triggerBoard(t, 120, PaletteANSI16)
	if !m.View().DisableBracketedPasteMode {
		t.Fatal("the board asked for bracketed paste")
	}
	key(m, 'g', 0)
	if m.View().DisableBracketedPasteMode {
		t.Fatal("a paste would reach the open picker as key presses")
	}
	before := visible(m)
	for _, text := range []string{"1\r", "\x1b[C2\n", "n note", "q"} {
		if _, cmd := m.Update(tea.PasteMsg{Content: text}); cmd != nil {
			t.Fatalf("pasting %q sent a request", text)
		}
	}
	equal(t, visible(m), before)
	if len(c.writes) != 0 || m.movePending || m.move == nil || m.move.note != "" || m.move.editing {
		t.Fatalf("a paste changed the picker or moved the card: %+v", c.writes)
	}
	key(m, tea.KeyEscape, 0)
	if !m.View().DisableBracketedPasteMode {
		t.Fatal("the board kept bracketed paste after the picker closed")
	}
}
