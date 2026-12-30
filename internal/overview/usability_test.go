package overview

import (
	"errors"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/contribyard/shipit/internal/daemon"
	"github.com/contribyard/shipit/internal/tracking"
	"github.com/contribyard/shipit/internal/usage"
)

// Task 83: the board's keys, hints, rows and figures say what they do.

// noCardKeys is the strip's Keys row without a selected card or header.
const noCardKeys = "Keys      ⇧F search   i inbox   p project   ? keys   q quit"

// staleKeys is the strip's Keys row while the board is disconnected.
const staleKeys = "Keys      r refresh   p project   ? keys   q quit"

func openCount(n int) *int { return &n }

// taskRow is the strip's Task row of a board.
func taskRow(t *testing.T, m *Model) (styled, plain string) {
	t.Helper()
	styledLines, plainLines := screen(t, m)
	for i, line := range plainLines {
		if strings.HasPrefix(line, "Task      ") {
			return styledLines[i], strings.TrimRight(line, " ")
		}
	}
	t.Fatalf("no Task row in\n%s", strings.Join(plainLines, "\n"))
	return "", ""
}

// Item 1: Esc clears a search and otherwise does nothing on the board; p
// is the only key to the project picker, and the Keys row says so.
func TestEscDismissesOnlyAndPOpensThePicker(t *testing.T) {
	m := desktopBoard(t, boardSnapshot())
	if cmd := key(m, tea.KeyEscape, 0); cmd != nil {
		t.Fatal("Esc on the board started a command")
	}
	equal(t, m.selection.owner, owner)
	equal(t, m.hasData, true)
	equal(t, m.card, "task-w1")

	shiftF(m)
	typeText(t, m, "run")
	key(m, tea.KeyEnter, 0)
	equal(t, m.query, "run")
	if cmd := key(m, tea.KeyEscape, 0); cmd != nil {
		t.Fatal("Esc clearing the search started a command")
	}
	equal(t, m.query, "")
	equal(t, m.selection.owner, owner)

	_, plain := screen(t, m)
	equal(t, plain[23], boardKeys("open"))
	contains(t, plain[23], "p project")
	if key(m, 'p', 0) == nil || m.selection.owner != "" {
		t.Fatal("p did not open the project picker")
	}
}

// Item 2: open inbox entries show in the header and on the inbox hint; a
// daemon that reports no count shows neither.
func TestBoardShowsOpenInboxEntries(t *testing.T) {
	snapshot := boardSnapshot()
	snapshot.OpenInbox = openCount(3)
	m := desktopBoard(t, snapshot)
	styled, plain := screen(t, m)
	equal(t, strings.HasSuffix(plain[0], "⚑ 3 need you · ● live · as of 15:04:05Z"), true)
	contains(t, styled[0], paint("⚑ 3 need you", sgrYellow)+paint(" · ", sgrFaint)+paint("●", sgrGreen))
	equal(t, plain[23], "Keys      ⏎ open   ⇧F search   i inbox 3   p project   ? keys   q quit")
	contains(t, styled[23], paint("i", sgrBold)+" "+paint("inbox 3", sgrFaint))

	for _, open := range []*int{nil, openCount(0)} {
		snapshot.OpenInbox = open
		m = desktopBoard(t, snapshot)
		_, plain = screen(t, m)
		equal(t, strings.HasSuffix(plain[0], "  ● live · as of 15:04:05Z"), true)
		lacks(t, plain[0], "need you")
		equal(t, plain[23], boardKeys("open"))
	}
}

// Item 3: Shift+A on a phase without automations says so on the Task row
// instead of doing nothing, until the flash expires or the next key.
func TestShiftAWithoutAutomationsFlashes(t *testing.T) {
	m := desktopBoard(t, boardSnapshot())
	cmd := shiftA(m)
	if cmd == nil {
		t.Fatal("the flash scheduled no expiry")
	}
	if m.menu != nil {
		t.Fatal("a phase without automations opened a menu")
	}
	styled, plain := taskRow(t, m)
	equal(t, plain, "Task      Shift+A · Ship has no autopilot, scripts or watchers")
	equal(t, styled, paint("Task      ", sgrFaint)+paint("Shift+A · Ship has no autopilot, scripts or watchers", sgrYellow))

	// The next key clears the flash.
	key(m, tea.KeyDown, 0)
	_, plain = taskRow(t, m)
	equal(t, plain, "Task      task-b1 · Ship · Blocked · rev 1")

	// The Overview tab names the selected card's phase.
	m.selection.phase = 0
	m.saved.all = []boardCard{{boardSnapshot().Cards[0], tracking.PhaseBacklog}}
	m.focus(stop{"task-q1", tracking.PhaseBacklog, tracking.StatusQueued})
	shiftA(m)
	_, plain = taskRow(t, m)
	equal(t, plain, "Task      Shift+A · Backlog has no autopilot, scripts or watchers")
}

// Item 3: Shift+R on a card whose menu would have only unavailable
// entries flashes instead of opening the menu, and the Run row offers no R.
func TestShiftRWithNothingRunnableFlashes(t *testing.T) {
	m, c := triggerBoard(t, 120, PaletteANSI16)
	m.focus(stop{"busy-card-1", tracking.PhaseBuild, tracking.StatusRunning})
	m.saved.flow.ExecutionPaused = true
	lacks(t, visible(m), "R run…")
	if shiftR(m) == nil || m.menu != nil {
		t.Fatal("Shift+R opened a menu with only unavailable entries")
	}
	_, plain := taskRow(t, m)
	equal(t, plain, "Task      Shift+R · nothing to run for this card")
	lacks(t, visible(m), "esc cancel")
	equal(t, len(c.calls), 0)

	// A legacy client without triggers flashes too.
	board := desktopBoard(t, boardSnapshot())
	if shiftR(board) == nil || board.menu != nil {
		t.Fatal("Shift+R without triggers opened a menu")
	}
	_, plain = taskRow(t, board)
	equal(t, plain, "Task      Shift+R · nothing to run for this card")
}

// Items 3 and 12: while the daemon is disconnected the Run row says so,
// the Keys row keeps only the keys that work, and the keys that need a
// live board say so on the Task row.
func TestDisconnectedBoardFlashesGuardedKeys(t *testing.T) {
	f := newInteractionFixture(t)
	m := dispatchBoard(t, f, 1, nil)
	m.loadErr = daemon.ErrUnavailable
	styled, plain := screen(t, m)
	equal(t, plain[22], "Run       unavailable · daemon disconnected · r retries")
	equal(t, styled[22], paint("Run       ", sgrFaint)+paint("unavailable · daemon disconnected · r retries", sgrFaint))
	equal(t, plain[23], staleKeys)

	for _, c := range []struct {
		code rune
		key  string
	}{{tea.KeyEnter, "⏎"}, {'s', "s"}, {'c', "c"}, {'h', "h"}, {'g', "g"}} {
		if cmd := key(m, c.code, 0); cmd == nil {
			t.Fatalf("%s flashed without an expiry", c.key)
		}
		if len(m.details) != 0 || m.move != nil || len(m.harnesses) != 0 {
			t.Fatalf("%s acted on a disconnected board", c.key)
		}
		styledRow, plainRow := taskRow(t, m)
		equal(t, plainRow, "Task      "+c.key+" needs a live board · daemon disconnected · r retries")
		contains(t, styledRow, paint(c.key+" needs a live board · daemon disconnected · r retries", sgrYellow))
	}

	// Another failed snapshot is named as the header names it.
	m.loadErr = errors.New("boom")
	key(m, 's', 0)
	_, plain = screen(t, m)
	equal(t, plain[21], "Task      s needs a live board · snapshot unavailable · r retries")
	equal(t, plain[22], "Run       unavailable · snapshot unavailable · r retries")
	equal(t, plain[23], staleKeys)

	// A collapsed header still expands while disconnected.
	m.loadErr = daemon.ErrUnavailable
	key(m, tea.KeySpace, 0)
	equal(t, m.heading, tracking.StatusWaitingForUser)
	if key(m, tea.KeyEnter, 0) != nil || m.heading != "" {
		t.Fatal("Enter did not expand the collapsed header")
	}
}

// Item 4: the strip and the search bar name Shift+F as ⇧F, and a selected
// collapsed status is a Task row like every other.
func TestStripHintsMatchTheKeys(t *testing.T) {
	m := desktopBoard(t, boardSnapshot())
	key(m, tea.KeySpace, 0)
	styled, plain := screen(t, m)
	equal(t, plain[21], "Task      Waiting for user · 1 collapsed")
	equal(t, styled[21], paint("Task      ", sgrFaint)+paint("Waiting for user · 1 collapsed", sgrFaint))
	equal(t, plain[23], boardKeys("expand"))
	key(m, tea.KeySpace, 0)
	shiftF(m)
	typeText(t, m, "one")
	key(m, tea.KeyEnter, 0)
	_, plain = screen(t, m)
	equal(t, plain[2], "/ one  5 of 6 in Ship   ⇧F edit  Esc clear")
}

// Item 13: on a phase tab with no match the bar says where the matches
// are, and the Keys row drops Enter whenever no card is selected.
func TestSearchSaysWhereItsMatchesAre(t *testing.T) {
	r := newPhaseReader()
	m := New(t.Context(), r, owner, false)
	_, _ = m.Update(tea.WindowSizeMsg{Width: 120, Height: 24})
	apply(m, m.load())
	apply(m, key(m, tea.KeyTab, 0))
	equal(t, m.selection.phase, 1)
	shiftF(m)
	typeText(t, m, "login api")
	_, plain := screen(t, m)
	equal(t, plain[2], "/ login api   0 of 1 in Backlog · 1 in Overview   ⏎ keep  Esc clear")
	// The Overview counts as the Overview tab would, phase names included.
	key(m, 'u', tea.ModCtrl)
	typeText(t, m, "ship")
	_, plain = screen(t, m)
	equal(t, plain[2], "/ ship   0 of 1 in Backlog · 1 in Overview   ⏎ keep  Esc clear")
	key(m, tea.KeyEnter, 0)
	_, plain = screen(t, m)
	equal(t, plain[2], "/ ship  0 of 1 in Backlog · 1 in Overview   ⇧F edit  Esc clear")
	equal(t, plain[23], noCardKeys)
	// A match keeps the plain count.
	key(m, tea.KeyEscape, 0)
	shiftF(m)
	typeText(t, m, "login")
	_, plain = screen(t, m)
	equal(t, plain[2], "/ login   1 of 1 in Backlog   ⏎ keep  Esc clear")

	// Without the Overview page loaded, the bar says what Overview does.
	m = New(t.Context(), r, owner, false)
	m.selection.phase = 1
	_, _ = m.Update(tea.WindowSizeMsg{Width: 120, Height: 24})
	apply(m, m.load())
	shiftF(m)
	typeText(t, m, "login api")
	_, plain = screen(t, m)
	equal(t, plain[2], "/ login api   0 of 1 in Backlog · Overview searches every phase   ⏎ keep  Esc clear")
	// Another page of the Overview does not count for this page.
	key(m, tea.KeyEscape, 0)
	apply(m, m.open(location{owner: owner, cursor: "task-b"}))
	m.selection = location{owner: owner, phase: 1}
	m.save(loaded{location: m.selection, board: tracking.OverviewSnapshot{Cards: r.cards[tracking.PhaseBacklog]}})
	shiftF(m)
	typeText(t, m, "login api")
	contains(t, plainView(m), "0 of 1 in Backlog · Overview searches every phase")
	// A new project forgets the Overview page.
	m.open(location{owner: another})
	m.selection.phase = 1
	m.save(loaded{location: m.selection, board: tracking.OverviewSnapshot{Cards: r.cards[tracking.PhaseBacklog]}})
	shiftF(m)
	typeText(t, m, "login api")
	contains(t, plainView(m), "0 of 1 in Backlog · Overview searches every phase")

	// The Overview tab itself never adds a note.
	m = New(t.Context(), r, owner, false)
	_, _ = m.Update(tea.WindowSizeMsg{Width: 120, Height: 24})
	apply(m, m.load())
	shiftF(m)
	typeText(t, m, "zzz")
	_, plain = screen(t, m)
	equal(t, plain[2], "/ zzz   0 of 6 in Overview   ⏎ keep  Esc clear")
}

// Item 15: a cut list says how many rows are above and below.
func TestCutListsSaySo(t *testing.T) {
	m := desktopBoard(t, boardSnapshot())
	_, _ = m.Update(tea.WindowSizeMsg{Width: 120, Height: 12})
	styled, plain := screen(t, m)
	equal(t, plain[3], heading("◆ Waiting for user 1"))
	equal(t, plain[6], listed("  ", "Block one", "task-b1"))
	equal(t, plain[7], "… 7 more below · ↓")
	equal(t, styled[7], paint("… 7 more below · ↓", sgrFaint))
	equal(t, plain[8], strings.Repeat("─", 120))

	// Scrolled to the middle, both markers show and the selection stays visible.
	for range 3 {
		key(m, tea.KeyDown, 0)
	}
	equal(t, m.card, "task-r2")
	_, plain = screen(t, m)
	equal(t, plain[3], "… 4 more above · ↑")
	equal(t, plain[4], heading("◐ Running 2"))
	equal(t, plain[6], selectedRow(listed("  ", "Run two", "task-r2")))
	equal(t, plain[7], "… 4 more below · ↓")

	// At the end only the rows above are counted.
	key(m, tea.KeyRight, 0)
	key(m, tea.KeyRight, 0)
	equal(t, m.card, "task-c1")
	_, plain = screen(t, m)
	equal(t, plain[3], "… 7 more above · ↑")
	equal(t, plain[4], heading("○ Queued 1"))
	equal(t, plain[7], selectedRow(listed("  ", "Done one", "task-c1")))

	// A list that fits has no marker; a space too small for markers is cut plainly.
	_, _ = m.Update(tea.WindowSizeMsg{Width: 120, Height: 24})
	lacks(t, plainView(m), "more")
	rows := m.boardRows(2)
	equal(t, len(rows), 2)
	lacks(t, strings.Join(rows, "\n"), "more")
}

// Item 15: within a status, cards are ordered by last update, newest
// first, with the task ID as the tie-breaker; cards without times keep
// their task ID order.
func TestCardsWithinAStatusAreOrderedByRecency(t *testing.T) {
	snapshot := boardSnapshot()
	snapshot.Cards = []tracking.OverviewCard{
		{TaskID: "task-q1", Title: "Old", Status: tracking.StatusQueued, UpdatedAt: boardAt.Add(-time.Hour)},
		{TaskID: "task-q2", Title: "New", Status: tracking.StatusQueued, UpdatedAt: boardAt},
		{TaskID: "task-q4", Title: "Same later ID", Status: tracking.StatusQueued, UpdatedAt: boardAt},
		{TaskID: "task-q3", Title: "Same earlier ID", Status: tracking.StatusQueued, UpdatedAt: boardAt},
		{TaskID: "task-q5", Title: "Never", Status: tracking.StatusQueued},
		{TaskID: "task-c2", Title: "Done later", Status: tracking.StatusComplete},
		{TaskID: "task-c1", Title: "Done earlier", Status: tracking.StatusComplete},
	}
	m := desktopBoard(t, snapshot)
	_, plain := screen(t, m)
	for i, line := range []string{
		heading("○ Queued 5"),
		selectedRow(listed("  ", "New", "task-q2")),
		listed("  ", "Same earlier ID", "task-q3"),
		listed("  ", "Same later ID", "task-q4"),
		listed("  ", "Old", "task-q1"),
		listed("  ", "Never", "task-q5"),
		heading("✓ Complete 2"),
		listed("  ", "Done earlier", "task-c1"),
		listed("  ", "Done later", "task-c2"),
	} {
		equal(t, plain[4+i], line)
	}
	// The sequence the arrows walk is the displayed order.
	key(m, tea.KeyDown, 0)
	equal(t, m.card, "task-q3")
	key(m, tea.KeyRight, 0)
	equal(t, m.card, "task-c1")
}

// Item 16: open metrics read as durations, draw no row without data and
// say when no provider reported quota.
func TestMetricsReadAsDurations(t *testing.T) {
	snapshot := boardSnapshot()
	v := snapshot.Metrics.MetricsValues
	v.LeadTime = tracking.DurationMetrics{Samples: 2, Unknown: 1, TotalSeconds: 15000}
	v.Phases[1].Seconds, v.Phases[1].StatusSeconds = 92.4, map[tracking.Status]float64{
		tracking.StatusComplete: 0.4, tracking.StatusRunning: 92, tracking.StatusQueued: 0, "review": 3600}
	m := desktopBoard(t, snapshot)
	key(m, 'm', 0)
	_, plain := screen(t, m)
	equal(t, plain[4], "Lead time to ship · 2h 05m mean · 2 measured · 1 unknown")
	equal(t, plain[5], "ship · 1m 32s · 1 exits · 2 queued · autopilot 3 runs / 1 failures")
	equal(t, plain[6], "running 1m 32s  complete <1s  review 1h 00m")
	equal(t, plain[7], "")
	equal(t, plain[8], heading("◆ Waiting for user 1"))

	// Without measured lead time, status time or phase figures, the rows go.
	v.LeadTime = tracking.DurationMetrics{Unknown: 2}
	v.Phases[1] = tracking.PhaseMetrics{Phase: tracking.PhaseShip}
	m = desktopBoard(t, snapshot)
	key(m, 'm', 0)
	_, plain = screen(t, m)
	equal(t, plain[3], "to Dec 09 15:04Z   m less")
	// The phase row always names the phase the figures belong to.
	equal(t, plain[4], "ship · <1s · 0 exits · 0 queued · autopilot 0 runs / 0 failures")
	equal(t, plain[5], "")
	equal(t, plain[6], heading("◆ Waiting for user 1"))
	lacks(t, plainView(m), "Lead time")
	v.LeadTime = tracking.DurationMetrics{Samples: 1, TotalSeconds: 3}
	v.Phases[1].Throughput = 1
	m = desktopBoard(t, snapshot)
	key(m, 'm', 0)
	_, plain = screen(t, m)
	equal(t, plain[4], "Lead time to ship · 3s mean · 1 measured")
	equal(t, plain[5], "ship · <1s · 1 exits · 0 queued · autopilot 0 runs / 0 failures")
	equal(t, plain[6], "")
}

func TestQuotaNotReportedIsOneRow(t *testing.T) {
	none := usage.Build(usage.Input{From: usageNow.Add(-time.Hour), To: usageNow, Now: usageNow})
	m, _ := usageBoard(t, PaletteANSI16, none, 80)
	key(m, 'm', 0)
	styled, plain := screen(t, m)
	equal(t, plain[8], "Quota not reported yet · refreshes every minute")
	equal(t, styled[8], paint("Quota not reported yet · refreshes every minute", sgrFaint))
	lacks(t, plainView(m), "Quota · account")
	equal(t, plain[9], "")
	contains(t, plain[10], "Tokens · 30d")

	// A harness that reported nothing has no row; a window it did not
	// report still reads unknown beside the one it did.
	one := usage.Build(usage.Input{From: usageNow.Add(-time.Hour), To: usageNow, Now: usageNow,
		Observations: []usage.Observation{usageWindow(usage.Codex, usage.FiveHour, 18, 151*time.Minute, time.Minute)}})
	m, _ = usageBoard(t, PaletteANSI16, one, 80)
	key(m, 'm', 0)
	_, plain = screen(t, m)
	contains(t, plain[8], "Quota · account")
	contains(t, plain[9], "Codex")
	contains(t, plain[9], "18%")
	contains(t, plain[9], "unknown")
	equal(t, plain[10], "")
	lacks(t, plainView(m), "Claude")
	lacks(t, plainView(m), "not reported")
}

// A Keys row wider than the terminal drops the search, move and inbox
// hints in that order rather than losing quit.
func TestKeysRowFitsTheTerminal(t *testing.T) {
	f := newInteractionFixture(t)
	m := dispatchBoard(t, f, 1, nil)
	m.saved.board.OpenInbox = openCount(12)
	_, plain := screen(t, m)
	equal(t, plain[23], "Keys      ⏎ open   g move   ⇧F search   i inbox 12   p project   ? keys   q quit")
	for _, c := range []struct {
		width int
		keys  string
	}{
		{80, "Keys      ⏎ open   g move   ⇧F search   i inbox 12   p project   ? keys   q quit"},
		{79, "Keys      ⏎ open   g move   i inbox 12   p project   ? keys   q quit"},
		{67, "Keys      ⏎ open   i inbox 12   p project   ? keys   q quit"},
		{58, "Keys      ⏎ open   p project   ? keys   q quit"},
	} {
		_, _ = m.Update(tea.WindowSizeMsg{Width: c.width, Height: 24})
		_, plain = screen(t, m)
		equal(t, plain[23], c.keys)
	}
}

// A flash ends with its own expiry, not an earlier flash's, and its tick
// carries the sequence it ends.
func TestFlashExpiresWithItsOwnTick(t *testing.T) {
	m := desktopBoard(t, boardSnapshot())
	m.flashDelay = time.Nanosecond
	cmd := shiftA(m)
	msg, ok := cmd().(flashExpired)
	if !ok || msg.seq != m.flashSeq {
		t.Fatalf("flash tick sent %#v for flash %d", msg, m.flashSeq)
	}
	first := msg
	m.flash = ""
	shiftA(m)
	_, _ = m.Update(first)
	_, plain := taskRow(t, m)
	equal(t, plain, "Task      Shift+A · Ship has no autopilot, scripts or watchers")
	_, _ = m.Update(flashExpired{m.flashSeq})
	_, plain = taskRow(t, m)
	equal(t, plain, "Task      task-w1 · Ship · Waiting for user · rev 1")
}

func TestHumanSeconds(t *testing.T) {
	for _, c := range []struct {
		seconds float64
		want    string
	}{{0, "<1s"}, {0.4, "<1s"}, {3, "3s"}, {60, "1m 00s"}, {92.4, "1m 32s"}, {3600, "1h 00m"}, {7500, "2h 05m"}, {90000, "1d 01h"}, {180000, "2d 02h"}} {
		equal(t, humanSeconds(c.seconds), c.want)
	}
}

// Item 6 in the trigger box: a long subject wraps at spaces, never inside
// a word.
func TestTriggerBoxWrapsSubjectsAtSpaces(t *testing.T) {
	m, _ := triggerBoard(t, 120, PaletteANSI16)
	long := strings.TrimSpace(strings.Repeat("longword ", 12))
	for i := range m.saved.board.Cards {
		if m.saved.board.Cards[i].TaskID == brokenID {
			m.saved.board.Cards[i].Title = long
		}
	}
	shiftR(m)
	key(m, '1', 0)
	words := 0
	for _, line := range plainLines(t, m) {
		if !strings.HasPrefix(line, "│") {
			continue
		}
		for _, w := range strings.Fields(strings.Trim(line, "│ ")) {
			if strings.Contains(w, "ongw") || strings.Contains(w, "ngwor") || strings.Contains(w, "gword") {
				if w != "longword" {
					t.Fatalf("a word is split in %q", line)
				}
				words++
			}
		}
	}
	equal(t, words, 12)
}

// The task view still opens a menu whose entries are all unavailable, so
// their reasons can be read; its footer offers only cancel.
func TestTaskMenuWithOnlyUnavailableEntriesOffersCancel(t *testing.T) {
	m, c := openTriggerDetail(t, 120)
	d := m.detail()
	d.flow.ExecutionPaused = true
	d.data.task.Status = tracking.StatusRunning
	shiftR(m)
	hasLine(t, m, "      Run delegate now · execution paused")
	hasLine(t, m, "esc cancel")
	key(m, tea.KeyEnter, 0)
	key(m, tea.KeyEscape, 0)
	lacks(t, visible(m), "Run delegate now · execution paused")
	equal(t, len(c.calls), 0)
}

// Task 83 correction: a flash names its key first and bounds the phase
// name as the card rows do, so the key survives an 80-column row even
// with the longest phase name a flow allows.
func TestFlashesNameTheKeyFirstAt80Columns(t *testing.T) {
	m := desktopBoard(t, boardSnapshot())
	_, _ = m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	long := tracking.Phase("review-of-a-very-long-phase-name")
	equal(t, len(long), 32)
	m.selection.phase = 0
	m.saved.all = []boardCard{{boardSnapshot().Cards[0], long}}
	m.focus(stop{"task-q1", long, tracking.StatusQueued})
	shiftA(m)
	_, plain := taskRow(t, m)
	equal(t, plain, "Task      Shift+A · review-of-a… has no autopilot, scripts or watchers")
	contains(t, plain, "Shift+A")
	contains(t, plain, "has no autopilot")

	m = desktopBoard(t, boardSnapshot())
	_, _ = m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	shiftA(m)
	_, plain = taskRow(t, m)
	equal(t, plain, "Task      Shift+A · Ship has no autopilot, scripts or watchers")
	key(m, 'R', tea.ModShift)
	_, plain = taskRow(t, m)
	equal(t, plain, "Task      Shift+R · nothing to run for this card")

	m.loadErr = daemon.ErrUnavailable
	key(m, tea.KeyEnter, 0)
	_, plain = taskRow(t, m)
	equal(t, plain, "Task      ⏎ needs a live board · daemon disconnected · r retries")
}

// Task 83 correction: the board hints are short enough for the whole
// Keys row of a movable card with an inbox count to fit 80 columns, so
// ⇧F search is shown there; fitHints stays the last resort.
func TestBoardKeysFitEightyColumnsWhole(t *testing.T) {
	f := newInteractionFixture(t)
	m := dispatchBoard(t, f, 1, nil)
	m.saved.board.OpenInbox = openCount(3)
	_, _ = m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	_, plain := screen(t, m)
	equal(t, plain[23], "Keys      ⏎ open   g move   ⇧F search   i inbox 3   p project   ? keys   q quit")
	equal(t, len([]rune(plain[23])) <= 80, true)
}
