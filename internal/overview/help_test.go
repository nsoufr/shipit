package overview

import (
	"slices"
	"strconv"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

// helpGroups are the group names of the key overlay, in the order they are
// drawn.
var helpGroups = []string{"Navigate", "Act", "Automate", "View"}

// openHelp opens the key overlay and returns the styled and plain rows.
func openHelp(t *testing.T, m *Model) (styled, plain []string) {
	t.Helper()
	m.help = false
	_, _ = m.Update(tea.KeyPressMsg{Code: '?', Text: "?"})
	return screen(t, m)
}

// groupRows returns the index of every group header row, in order, and
// checks that each is bold in the accent tone with one blank row before it.
func groupRows(t *testing.T, m *Model, styled, plain []string) map[string]int {
	t.Helper()
	found := map[string]int{}
	order := []string{}
	for i, row := range plain {
		if !slices.Contains(helpGroups, row) {
			continue
		}
		equal(t, styled[i], m.tint(row, toneAccent, sgrBold))
		if i > 2 {
			equal(t, plain[i-1], "")
		}
		found[row] = i
		order = append(order, row)
	}
	want := slices.DeleteFunc(slices.Clone(helpGroups), func(g string) bool { _, ok := found[g]; return !ok })
	equal(t, strings.Join(order, " "), strings.Join(want, " "))
	return found
}

// keyRows checks every key row of the overlay: the key fits its column, the
// description fits 60 columns and no key row is a group header in disguise.
func keyRows(t *testing.T, m *Model) {
	t.Helper()
	_, keys := m.helpKeys()
	for i := 0; i+1 < len(keys); i += 2 {
		if w := ansi.StringWidth(keys[i]); w > 17 {
			t.Fatalf("key %q is %d columns wide", keys[i], w)
		}
		if w := ansi.StringWidth(keys[i+1]); w > 60 {
			t.Fatalf("description of %q is %d columns wide: %q", keys[i], w, keys[i+1])
		}
		if keys[i+1] == "" && !slices.Contains(helpGroups, keys[i]) {
			t.Fatalf("key %q has no description", keys[i])
		}
	}
}

// rowOf returns the index of the key row for a key, and fails without one.
func rowOf(t *testing.T, plain []string, key string) int {
	t.Helper()
	for i, row := range plain {
		if strings.HasPrefix(row, key+" ") && strings.TrimSpace(strings.TrimPrefix(row, key)) != "" {
			return i
		}
	}
	t.Fatalf("no row for %q in:\n%s", key, strings.Join(plain, "\n"))
	return -1
}

// between asserts that a key row lies inside a group: after its header and
// before the next one.
func between(t *testing.T, groups map[string]int, plain []string, key, group string) {
	t.Helper()
	row := rowOf(t, plain, key)
	start, end := groups[group], len(plain)
	for _, at := range groups {
		if at > start && at < end {
			end = at
		}
	}
	if row < start || row > end {
		t.Fatalf("%q is on row %d, outside %s (%d–%d)", key, row, group, start, end)
	}
}

func TestHelpOverlayGroupsTheBoardKeys(t *testing.T) {
	m := desktopBoard(t, boardSnapshot())
	_, _ = m.Update(tea.WindowSizeMsg{Width: 120, Height: 40})
	styled, plain := openHelp(t, m)
	keyRows(t, m)
	equal(t, plain[0], "Keys · Board")
	equal(t, plain[1], "")
	equal(t, plain[2], "Navigate")
	groups := groupRows(t, m, styled, plain)
	equal(t, len(groups), 4)
	for key, group := range map[string]string{
		"Tab / Shift-Tab": "Navigate", "↑ ↓": "Navigate", "← →": "Navigate", "PgUp / PgDn": "Navigate", "Esc": "Navigate", "p": "Navigate",
		"Shift+↑ / Shift+↓": "Navigate",
		"⏎ Enter":           "Act", "s": "Act", "c": "Act", "h": "Act", "g": "Act", "u": "Act", "Shift+R": "Act", "Shift+P": "Act",
		"Shift+A": "Automate", "i": "Automate",
		"Space": "View", "Shift+F": "View", "m": "View", "r": "View", "?": "View", "q": "View",
	} {
		between(t, groups, plain, key, group)
	}
	// Enter leads Act, and the range review of s follows the phase skill.
	equal(t, plain[groups["Act"]+1], "⏎ Enter           Open the selected task, or expand a collapsed status")
	equal(t, plain[groups["Act"]+2], "s                 Run the phase skill in the harness")
	equal(t, plain[groups["Act"]+3], "s                 Review one phase skill for the selected range")
	// Esc only clears; with a range it clears that first.
	equal(t, plain[rowOf(t, plain, "Esc")], "Esc               Clear the search or the selected range")
	equal(t, plain[rowOf(t, plain, "p")], "p                 Choose another project")
	equal(t, plain[rowOf(t, plain, "Shift+A")], "Shift+A           Autopilot, script and watchers of this or the card’s phase")
	// Quit closes the View group, and nothing follows it.
	equal(t, plain[rowOf(t, plain, "q")], "q                 Quit")
	equal(t, strings.TrimSpace(strings.Join(plain[rowOf(t, plain, "q")+1:len(plain)-1], "")), "")
	// Nothing to scroll: the footer offers close and quit alone.
	equal(t, plain[len(plain)-1], "? close  Esc close  q quit")
	key(m, tea.KeyDown, 0)
	_, after := screen(t, m)
	equal(t, strings.Join(after, "\n"), strings.Join(plain, "\n"))

	// On the Overview tab there is no range, so Esc clears the search alone.
	m.help = false
	m.selection.phase = 0
	_, plain = openHelp(t, m)
	equal(t, plain[rowOf(t, plain, "Esc")], "Esc               Clear the search")
	if slices.ContainsFunc(plain, func(row string) bool { return strings.HasPrefix(row, "Shift+↑") }) {
		t.Fatal("the Overview tab offers a card range")
	}
	keyRows(t, m)
}

func TestHelpOverlayScrollsWhenItDoesNotFit(t *testing.T) {
	m := desktopBoard(t, boardSnapshot())
	// The whole overlay, to count its rows: title, a blank row, then the
	// groups through q.
	_, _ = m.Update(tea.WindowSizeMsg{Width: 80, Height: 60})
	_, plain := openHelp(t, m)
	total := rowOf(t, plain, "q") - 1
	m.help = false

	_, _ = m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	styled, plain := openHelp(t, m)
	equal(t, len(plain), 24)
	equal(t, plain[0], "Keys · Board")
	equal(t, plain[2], "Navigate")
	// Twenty rows show, the twenty-first says how many are below.
	shown := 20
	below := total - shown
	equal(t, plain[22], "… "+itoa(below)+" more below · ↓")
	equal(t, styled[22], m.tint(plain[22], toneDim))
	equal(t, plain[23], "? close  Esc close  q quit  ↑ ↓ scroll")
	equal(t, plain[3], "Tab / Shift-Tab   Next or previous tab: Overview, then each phase")

	// One row down: the first visible row says one is above and stands in
	// the row that left, so the window still ends where it did.
	key(m, tea.KeyDown, 0)
	_, plain = openHelpRows(t, m)
	equal(t, plain[2], "… 1 more above · ↑")
	equal(t, plain[3], "Tab / Shift-Tab   Next or previous tab: Overview, then each phase")
	equal(t, plain[22], "… "+itoa(below)+" more below · ↓")
	key(m, tea.KeyDown, 0)
	_, plain = openHelpRows(t, m)
	equal(t, plain[2], "… 2 more above · ↑")
	equal(t, plain[22], "… "+itoa(below-1)+" more below · ↓")
	key(m, tea.KeyUp, 0)
	key(m, tea.KeyUp, 0)
	_, plain = openHelpRows(t, m)
	equal(t, plain[2], "Navigate")

	// A page down reaches the end in one step here; the end has no more
	// below and keeps the overlay's last key on its last row.
	key(m, tea.KeyPgDown, 0)
	_, plain = openHelpRows(t, m)
	equal(t, plain[22], "q                 Quit")
	equal(t, plain[2], "… "+itoa(total-20)+" more above · ↑")
	if strings.Contains(strings.Join(plain, "\n"), "more below") {
		t.Fatalf("the end still says more below:\n%s", strings.Join(plain, "\n"))
	}
	// Further down changes nothing.
	key(m, tea.KeyDown, 0)
	key(m, tea.KeyPgDown, 0)
	_, again := openHelpRows(t, m)
	equal(t, strings.Join(again, "\n"), strings.Join(plain, "\n"))
	// Page up returns to the top, and above the top is the top.
	key(m, tea.KeyPgUp, 0)
	key(m, tea.KeyUp, 0)
	_, plain = openHelpRows(t, m)
	equal(t, plain[2], "Navigate")
	// The reach of the end is asserted key by key as well.
	for i := 0; i < total; i++ {
		key(m, tea.KeyDown, 0)
	}
	_, plain = openHelpRows(t, m)
	equal(t, plain[22], "q                 Quit")

	// Closing and reopening starts at the top again.
	key(m, tea.KeyEscape, 0)
	equal(t, m.help, false)
	_, plain = openHelp(t, m)
	equal(t, plain[2], "Navigate")
	equal(t, m.card, "task-w1")

	// A taller terminal shows everything, and a stale scroll is clamped.
	for i := 0; i < total; i++ {
		key(m, tea.KeyDown, 0)
	}
	_, _ = m.Update(tea.WindowSizeMsg{Width: 80, Height: 60})
	_, plain = openHelpRows(t, m)
	equal(t, plain[2], "Navigate")
	equal(t, plain[len(plain)-1], "? close  Esc close  q quit")
}

// openHelpRows reads the open overlay.
func openHelpRows(t *testing.T, m *Model) (styled, plain []string) {
	t.Helper()
	equal(t, m.help, true)
	return screen(t, m)
}

func itoa(n int) string { return strconv.Itoa(n) }

func TestHelpOverlayGroupsTheTaskKeys(t *testing.T) {
	f := newInteractionFixture(t)
	m := New(t.Context(), f, owner, false)
	_, _ = m.Update(tea.WindowSizeMsg{Width: 120, Height: 40})
	show := func(at detailLocation) (styled, plain []string) {
		t.Helper()
		at.owner, at.task = owner, f.value.ID
		m.details = []detailState{{detailLocation: at}}
		styled, plain = openHelp(t, m)
		keyRows(t, m)
		return styled, plain
	}

	styled, plain := show(detailLocation{panel: summary})
	equal(t, plain[0], "Keys · Summary")
	groups := groupRows(t, m, styled, plain)
	// A task has nothing to automate from its tabs, so the group is absent.
	equal(t, len(groups), 3)
	for key, group := range map[string]string{
		"Tab / Shift-Tab": "Navigate", "↑ ↓": "Navigate", "← →": "Navigate", "PgUp / PgDn": "Navigate", "A": "Navigate", "Esc": "Navigate",
		"s": "Act", "c": "Act", "h": "Act", "1–9": "Act", "x": "Act", "Shift+←": "Act", "r": "Act", "a": "Act", "g": "Act", "Shift+R": "Act",
		"Space / ⏎ Enter": "View", "+ / -": "View", "v": "View", "?": "View", "q": "View",
	} {
		between(t, groups, plain, key, group)
	}
	equal(t, plain[rowOf(t, plain, "Tab / Shift-Tab")], "Tab / Shift-Tab   Next or previous tab")
	equal(t, plain[rowOf(t, plain, "Esc")], "Esc               Back")
	equal(t, plain[rowOf(t, plain, "A")], "A                 Below 100 columns: expand or fold the agent sidebar")
	// s continues on a second row without a key, and so does r.
	equal(t, plain[rowOf(t, plain, "s")], "s                 Run the phase skill in the harness")
	equal(t, plain[rowOf(t, plain, "s")+1], "                  A digit in the skill picker chooses a skill")
	equal(t, plain[rowOf(t, plain, "a")], "a                 Card moves and inbox actions, or a digit in the action menu")
	r := rowOf(t, plain, "r")
	equal(t, plain[r], "r                 Return or reload: one session returns, none reloads")
	equal(t, plain[r+1], "                  +N more · r lists all chooses from every running session")

	// The record tabs select records; Artifacts previews with Enter under
	// Act and browses versions under View.
	styled, plain = show(detailLocation{panel: artifacts})
	groups = groupRows(t, m, styled, plain)
	between(t, groups, plain, "⏎ Enter", "Act")
	between(t, groups, plain, "v", "View")
	equal(t, plain[rowOf(t, plain, "v")], "v                 Browse versions of the selected artifact")
	equal(t, plain[rowOf(t, plain, "↑ ↓")], "↑ ↓               Select a record, or scroll without records")
	if slices.ContainsFunc(plain, func(row string) bool { return strings.HasPrefix(row, "g ") }) {
		t.Fatal("Artifacts offers Move card")
	}

	// Conversations: Enter or r attaches, with two continuation rows.
	styled, plain = show(detailLocation{panel: talks})
	groups = groupRows(t, m, styled, plain)
	row := rowOf(t, plain, "⏎ / r")
	between(t, groups, plain, "⏎ / r", "Act")
	equal(t, plain[row], "⏎ / r             Attach to the selected conversation, or review resuming it")
	equal(t, plain[row+1], "                  Autopilot: resumes once its run is ready; none when released")
	equal(t, plain[row+2], "                  A daemon run attaches while it runs, else reviews resuming")
	equal(t, plain[rowOf(t, plain, "v")], "v                 Open Conversations from every task tab except Artifacts")

	// The inbox views group too, and keep their own Esc wording.
	styled, plain = show(detailLocation{panel: inbox})
	groups = groupRows(t, m, styled, plain)
	equal(t, len(groups), 3)
	between(t, groups, plain, "⏎ Enter", "Act")
	between(t, groups, plain, "r", "View")
	equal(t, plain[rowOf(t, plain, "Esc")], "Esc               Back to the board")
	equal(t, plain[rowOf(t, plain, "PgUp / PgDn")], "PgUp / PgDn       Previous or next page of records, or scroll a page")
	styled, plain = show(detailLocation{panel: inboxEntry})
	groups = groupRows(t, m, styled, plain)
	for key, group := range map[string]string{"↑ ↓": "Navigate", "⏎ Enter": "Act", "t": "Act", "a": "Act", "r": "View", "Esc": "Navigate"} {
		between(t, groups, plain, key, group)
	}
	styled, plain = show(detailLocation{panel: versions})
	groups = groupRows(t, m, styled, plain)
	between(t, groups, plain, "⏎ Enter", "Act")
	equal(t, plain[rowOf(t, plain, "⏎ Enter")], "⏎ Enter           Preview the selected version")
	styled, plain = show(detailLocation{panel: preview})
	groups = groupRows(t, m, styled, plain)
	for key, group := range map[string]string{"↑ ↓ ← →": "Navigate", "PgUp / PgDn": "Navigate", "a": "Act", "g": "Act", "r": "View", "Esc": "Navigate"} {
		between(t, groups, plain, key, group)
	}

	// A group without keys is not drawn at all.
	equal(t, len(group(groupAutomate)), 0)
	equal(t, grouped(group(groupAutomate)), false)

	// Short overlays stay flat: no group rows, and ? and q close the list.
	m.help = false
	m.details = nil
	m.selection = location{owner: owner, phase: 1}
	m.move = &movePicker{}
	styled, plain = openHelp(t, m)
	equal(t, plain[0], "Keys · Move")
	equal(t, len(groupRows(t, m, styled, plain)), 0)
	equal(t, plain[rowOf(t, plain, "?")], "?                 Show or hide keys")
	equal(t, plain[rowOf(t, plain, "?")+1], "q                 Quit")
	equal(t, plain[rowOf(t, plain, "?")+2], "")
	m.move, m.menu = nil, &triggerMenu{}
	_, plain = openHelp(t, m)
	equal(t, plain[0], "Keys · Automations")
	equal(t, plain[2], "↑ ↓               Choose an entry")
	equal(t, plain[3], "1–9 / ⏎ Enter     Review a numbered or selected entry")
	m.menu.chosen = true
	_, plain = openHelp(t, m)
	equal(t, plain[2], "y                 Confirm the displayed trigger")
	equal(t, plain[3], "Esc               Cancel")
	equal(t, plain[4], "?                 Show or hide keys")
}
