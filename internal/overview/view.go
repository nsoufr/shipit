package overview

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/contribyard/shipit/internal/daemon"
	"github.com/contribyard/shipit/internal/tracking"
)

var phaseNames = []string{"Backlog", "Shaping", "Build", "QA", "Ship", "TAD"}

// stripRows is the selected-card strip pinned to the bottom of the board:
// a rule and the labelled Task, Run and Keys rows.
const stripRows = 4

// stripLabel is the width of a strip row's label.
const stripLabel = 10

// outlinedTabsHeight is the terminal height from which the tabs are drawn
// outlined, on three rows. Shorter terminals get the one-row tabs.
const outlinedTabsHeight = 30

// idWidth is the number of task ID characters shown on rows and the strip.
const idWidth = 8

const minTerminalWidth, minTerminalHeight = 20, 8

func (m *Model) terminalTooSmall() bool {
	return m.width < minTerminalWidth || m.height < minTerminalHeight
}

func (m *Model) View() tea.View {
	var lines []string
	switch {
	case m.terminalTooSmall():
		lines = []string{"Terminal too small", "q Quit"}
	case m.help:
		lines = m.helpView()
	case len(m.details) != 0:
		lines = m.detailView()
	case m.batch != nil:
		lines = m.batchLines(m.height)
	case m.selection.owner == "":
		lines = m.projectView()
	default:
		lines = m.boardView()
	}
	lines = lines[:min(len(lines), m.height)]
	for i, line := range lines {
		lines[i] = ansi.Truncate(line, m.width, "")
	}
	v := tea.NewView(strings.Join(lines, "\n"))
	v.AltScreen = true
	// A paste is text for a task's inputs and for the move note. The open
	// picker takes it whole, so that it never arrives as keys that choose
	// and send a move.
	v.DisableBracketedPasteMode = len(m.details) == 0 && m.move == nil
	return v
}

// header puts the bold title on the left and the page and connection state
// on the right. The title is truncated first so the state stays visible.
func (m *Model) header(title string, more bool) string {
	right := m.status()
	if page := pageIndicator(len(m.pages), more); m.hasData && page != "" {
		right = paint(page, sgrFaint) + "  " + right
	}
	room := max(0, m.width-ansi.StringWidth(right)-2)
	left := paint(ansi.Truncate(title, room, "…"), sgrBold)
	gap := max(2, m.width-ansi.StringWidth(left)-ansi.StringWidth(right))
	return left + strings.Repeat(" ", gap) + right
}

func pageIndicator(index int, more bool) string {
	page := fmt.Sprintf("p%d", index+1)
	if index > 0 {
		page = "‹ " + page
	} else if !more {
		return ""
	}
	if more {
		page += " ›"
	}
	return page
}

func (m *Model) status() string {
	stale := ""
	switch {
	case !m.hasData:
	case m.selection.owner == "":
		stale = " · showing stale list"
	default:
		stale = " · stale since " + m.saved.board.At.UTC().Format("15:04:05") + "Z"
	}
	switch {
	case errors.Is(m.loadErr, daemon.ErrUnavailable):
		return m.tint("✕ daemon disconnected", toneFailure) + m.tint(stale, toneDim)
	case errors.Is(m.loadErr, tracking.ErrNotFound):
		return m.tint("✕ project is not registered", toneFailure)
	case m.loadErr != nil:
		return m.tint("✕ snapshot unavailable", toneFailure) + m.tint(stale, toneDim)
	case !m.hasData:
		return m.tint("Loading…", toneDim)
	case m.selection.owner == "":
		return m.tint("●", toneSuccess) + m.tint(" live", toneDim)
	default:
		return m.inboxBadge() + m.tint("●", toneSuccess) + m.tint(" live · as of "+m.saved.board.At.UTC().Format("15:04:05")+"Z", toneDim)
	}
}

// inboxBadge counts the project's open inbox entries before the live
// status. A daemon that reports no count, or none open, shows nothing.
func (m *Model) inboxBadge() string {
	if n := m.saved.board.OpenInbox; n != nil && *n > 0 {
		return m.tint(fmt.Sprintf("⚑ %d need you", *n), toneWarning) + m.tint(" · ", toneDim)
	}
	return ""
}

// staleReason is why a stale board cannot act, in the header's words.
func (m *Model) staleReason() string {
	if errors.Is(m.loadErr, daemon.ErrUnavailable) {
		return "daemon disconnected"
	}
	return "snapshot unavailable"
}

// hints renders key/label pairs with bold keys and faint labels.
func hints(pairs ...string) string {
	parts := make([]string, 0, len(pairs)/2)
	for i := 0; i+1 < len(pairs); i += 2 {
		parts = append(parts, paint(pairs[i], sgrBold)+" "+paint(pairs[i+1], sgrFaint))
	}
	return strings.Join(parts, "  ")
}

// keyHints renders the board's key/label pairs: bold keys, dim labels.
func (m *Model) keyHints(pairs ...string) string {
	parts := make([]string, 0, len(pairs)/2)
	for i := 0; i+1 < len(pairs); i += 2 {
		parts = append(parts, paint(pairs[i], sgrBold)+" "+m.tint(pairs[i+1], toneDim))
	}
	return strings.Join(parts, "   ")
}

// fill pads lines with empty rows so the footer stays on the last row.
func fill(lines []string, rows int) []string {
	for len(lines) < rows {
		lines = append(lines, "")
	}
	return lines
}

func (m *Model) projectView() []string {
	lines := []string{m.header("Shipit  /  Projects", m.saved.projects.NextCursor != "")}
	if m.hasData {
		items := m.saved.projects.Items
		focus := slices.IndexFunc(items, func(item tracking.Project) bool { return item.ID == m.project })
		space := max(0, m.height-len(lines)-1)
		start := max(0, focus-space+1)
		for _, item := range items[min(len(items), start):min(len(items), start+space)] {
			name := safe(item.Name)
			if item.ID == m.project {
				name = paint(name, sgrBold)
			}
			lines = append(lines, boardMarker(item.ID == m.project)+name+paint("  ·  "+string(item.ID[:12]), sgrFaint))
		}
		switch {
		case len(items) != 0:
		case len(m.pages) == 0 && m.saved.projects.NextCursor == "":
			lines = append(lines, paint("No registered projects", sgrFaint))
		default:
			lines = append(lines, paint("No projects on this page", sgrFaint))
		}
	}
	return append(fill(lines, m.height-1), hints("?", "keys", "⏎", "open", "q", "quit"))
}

func (m *Model) boardView() []string {
	lines := append([]string{m.header("Shipit  /  "+safe(m.saved.board.Name), m.saved.board.Next != "")}, m.tabs()...)
	if m.result != "" {
		lines = append(lines, m.result)
	}
	if len(m.cardRange) > 1 {
		lines = append(lines, fmt.Sprintf("%d selected · s review skills · Esc clear", len(m.cardRange)))
	}
	if m.searching || m.query != "" {
		lines = append(lines, m.searchLine())
	}
	metrics := m.metricRows()
	space := max(1, m.height-len(lines)-stripRows-2)
	lines = append(lines, metrics[:min(len(metrics), space)]...)
	if m.height >= 16 {
		lines = append(lines, "")
	}
	space = max(0, m.height-len(lines)-stripRows)
	switch {
	case m.move != nil:
		picker := m.moveLines(space)
		lines = append(lines, picker[:min(len(picker), space)]...)
	case m.menu != nil:
		menu := m.menuLines()
		lines = append(lines, menu[:min(len(menu), space)]...)
	case m.hasData:
		lines = append(lines, m.boardRows(space)...)
	}
	return append(fill(lines, m.height-stripRows), m.selectedStrip()...)
}

// searchLine shows the query of the current tab, a cursor while the input
// has focus, how many of the tab's cards on this page match and, on a
// phase tab without a match, where the matches are.
func (m *Model) searchLine() string {
	line := paint("/", sgrBold, sgrCyan) + " " + safe(m.query)
	keys := hints("⇧F", "edit", "Esc", "clear")
	if m.searching {
		line += paint(" ", sgrReverse)
		keys = hints("⏎", "keep", "Esc", "clear")
	}
	if m.hasData {
		scope := "Overview"
		if m.selection.phase > 0 {
			scope = phaseName(m.tabPhases()[m.selection.phase-1])
		}
		line += "  " + paint(fmt.Sprintf("%d of %d in %s", len(m.sequence()), len(m.cards()), scope)+m.searchNote(), sgrFaint)
	}
	return line + "   " + keys
}

// searchNote says where a phase tab's matches are when it has none: how
// many the loaded Overview page of this range holds, as that tab would
// count them, or that Overview searches every phase.
func (m *Model) searchNote() string {
	if m.selection.phase == 0 || len(m.sequence()) != 0 {
		return ""
	}
	o := m.overview
	if o == nil || o.cursor != m.selection.cursor {
		return " · Overview searches every phase"
	}
	n := 0
	for _, card := range o.all {
		if m.matchesOn(card, 0) {
			n++
		}
	}
	return fmt.Sprintf(" · %d in Overview", n)
}

// selectedStrip describes the selected card or collapsed status below the
// list: a rule, then the Task row with the card's identity and summary, the
// Run row with its dispatch keys and the Keys row. Rows without content stay
// blank, so the strip keeps its height. A flash replaces the Task row.
func (m *Model) selectedStrip() []string {
	task, run := "", ""
	if m.hasData {
		task = m.stripRow("Task", m.tint("No card selected", toneDim))
	}
	if i := slices.IndexFunc(m.sections(), m.holds); i >= 0 && m.heading != "" {
		s := m.sections()[i]
		task = m.stripRow("Task", m.tint(fmt.Sprintf("%s · %d collapsed", s.name, len(s.cards)), toneDim))
	}
	cards := m.cards()
	if i := slices.IndexFunc(cards, m.selected); i >= 0 {
		task, run = m.taskRow(cards[i]), m.runRow()
	}
	if m.flash != "" {
		task = m.stripRow("Task", m.tint(m.flash, toneWarning))
	}
	keys := m.stripRow("Keys", m.boardKeys())
	switch {
	case m.move != nil:
		keys = m.stripRow("Keys", m.moveKeys())
	case m.menu != nil:
		keys = m.stripRow("Keys", m.menuKeys())
	}
	return []string{m.tint(strings.Repeat("─", m.width), toneRule), task, run, keys}
}

// taskRow is the strip's Task row of the selected card: its bold short ID,
// the dim phase, status and revision, then its summary.
func (m *Model) taskRow(card boardCard) string {
	status := safe(string(card.Status))
	if index := slices.IndexFunc(boardStatuses, func(l statusLabel) bool { return l.status == card.Status }); index >= 0 {
		status = boardStatuses[index].name
	}
	task := m.stripRow("Task", paint(shortID(card.TaskID), sgrBold)+
		m.tint(fmt.Sprintf(" · %s · %s · rev %d", phaseName(card.phase), status, card.Revision), toneDim))
	if summary := safe(card.Summary); summary != "" {
		task += "   " + summary
	}
	return task
}

// runRow is the strip's Run row of the selected card: its dispatch keys,
// or why a stale board offers none.
func (m *Model) runRow() string {
	if m.loadErr != nil {
		return m.stripRow("Run", m.tint("unavailable · "+m.staleReason()+" · r retries", toneDim))
	}
	o, _ := m.boardOffer()
	return m.stripRow("Run", m.runActions(o))
}

// boardKeys is the strip's Keys row: the keys that act on the board now.
// A stale board keeps refresh, project, help and quit. A row wider than
// the terminal drops the search, move and inbox hints, in that order, so
// the hints that stay are whole.
func (m *Model) boardKeys() string {
	if m.loadErr != nil {
		return m.keyHints("r", "refresh", "p", "project", "?", "all keys", "q", "quit")
	}
	var pairs [][2]string
	switch {
	case m.heading != "":
		pairs = append(pairs, [2]string{"⏎", "expand"})
	case m.card != "":
		pairs = append(pairs, [2]string{"⏎", "open task"})
	}
	if _, ok := m.movable(); ok {
		pairs = append(pairs, [2]string{"g", "move"})
	}
	inbox := "inbox"
	if n := m.saved.board.OpenInbox; n != nil && *n > 0 {
		inbox = fmt.Sprintf("inbox %d", *n)
	}
	pairs = append(pairs, [2]string{"⇧F", "search"}, [2]string{"i", inbox}, [2]string{"p", "project"}, [2]string{"?", "all keys"}, [2]string{"q", "quit"})
	return m.fitHints(pairs, "⇧F", "g", "i")
}

// fitHints renders key hints, dropping the keys named in order while the
// row with its strip label is wider than the terminal.
func (m *Model) fitHints(pairs [][2]string, drop ...string) string {
	render := func() string {
		flat := make([]string, 0, 2*len(pairs))
		for _, p := range pairs {
			flat = append(flat, p[0], p[1])
		}
		return m.keyHints(flat...)
	}
	row := render()
	for _, key := range drop {
		if ansi.StringWidth(row)+stripLabel <= m.width {
			break
		}
		pairs = slices.DeleteFunc(pairs, func(p [2]string) bool { return p[0] == key })
		row = render()
	}
	return row
}

// stripRow is a strip row: its dim label padded to stripLabel cells, then
// its content.
func (m *Model) stripRow(label, content string) string {
	return m.tint(fmt.Sprintf("%-*s", stripLabel, label), toneDim) + content
}

// runActions are the dispatch keys the selected card offers: the phase
// skill on the accent key block, then the custom prompt and the harness
// switch. When this terminal cannot dispatch, the reason replaces s and c.
func (m *Model) runActions(o offer) string {
	var parts []string
	if o.picker && o.blocked == "" {
		parts = append(parts, m.keyBlock("s")+" "+paint("choose a phase skill", sgrBold))
	} else if o.skill != "" && o.blocked == "" {
		skill := m.keyBlock("s") + " " + paint(o.skill, sgrBold) + m.tint(" in "+o.harness.Name(), toneDim)
		if o.inline {
			skill += m.tint(" (inline)", toneDim)
		}
		parts = append(parts, skill)
	}
	if o.blocked != "" {
		parts = append(parts, m.tint("✕ "+o.blocked, toneWarning))
	} else {
		parts = append(parts, m.keyHints("c", "custom prompt"))
	}
	var menus []string
	if card, ok := m.selectedCard(); ok && slices.ContainsFunc(m.cardTriggers(m.saved.flow, card), available) {
		menus = append(menus, m.keyHints("R", "run…"))
	}
	if declaredPhase(m.saved.flow, m.autopilotPhase()).Autopilot != nil {
		menus = append(menus, m.keyHints("A", "automations"))
	}
	if m.width < sidebarThreshold {
		parts = append(menus, parts...)
	} else {
		parts = append(parts, menus...)
	}
	parts = append(parts, m.keyHints("h", "switch to "+o.harness.other().Name()))
	return strings.Join(parts, "   ")
}

type tabLabels struct {
	names   []string
	numbers []string
}

// tabLabels builds each name and whole-project count. During tab navigation
// it uses the text from the last displayed snapshot until the new one arrives.
func (m *Model) tabLabels() tabLabels {
	if m.pendingTabs.names != nil {
		return m.pendingTabs
	}
	counts := m.saved.board.PhaseCounts
	phaseList := m.tabPhases()
	names := make([]string, len(phaseList)+1)
	names[0] = "Overview"
	numbers := make([]string, len(names))
	total := 0
	for i, phase := range phaseList {
		names[i+1] = phaseName(phase)
		if state := m.saved.flow.AutopilotLabel(phase); state != "" {
			names[i+1] += " · autopilot " + state
		}
		if n, ok := counts[phase]; ok {
			numbers[i+1] = fmt.Sprint(n)
			total += n
		}
	}
	if len(counts) != 0 {
		if all, ok := counts["overview"]; ok {
			total = all
		}
		numbers[0] = fmt.Sprint(total)
	}
	return tabLabels{names, numbers}
}

func (m *Model) tabs() []string {
	labels := m.tabLabels()
	if m.height < outlinedTabsHeight {
		return []string{m.flatTabs(labels.names, labels.numbers)}
	}
	return m.outlinedTabs(labels.names, labels.numbers)
}

// flatTabs is the one-row form: the selected tab reversed and bold, the
// others faint. The row scrolls so the selected tab stays visible.
func (m *Model) flatTabs(names, numbers []string) string {
	selected := []sgr{sgrReverse, sgrBold}
	if m.loadErr != nil {
		selected = []sgr{sgrReverse, sgrFaint}
	}
	labels := make([]string, len(names))
	for i, name := range names {
		labels[i] = " " + strings.TrimSpace(name+" "+numbers[i]) + " "
	}
	start := 0
	for start < m.selection.phase && ansi.StringWidth(strings.Join(labels[start:m.selection.phase+1], " ")) > m.width {
		start++
	}
	for i := range labels {
		if i == m.selection.phase {
			labels[i] = paint(labels[i], selected...)
		} else {
			labels[i] = paint(labels[i], sgrFaint)
		}
	}
	return strings.Join(labels[start:], " ")
}

// tabGap is the cells before tab i of the outlined tabs: three between
// Overview and Backlog, one holding the pipeline's › between phases.
func tabGap(i int) int {
	if i == 1 {
		return 3
	}
	return 1
}

// outlinedTabs draws every tab as a box on a full-width baseline. The
// selected tab is outlined in the active tone under a purple top edge and
// open at the bottom; the others are closed by the baseline. Names are
// bold in their phase tone and counts dim. The row scrolls so the selected
// tab stays visible.
func (m *Model) outlinedTabs(names, numbers []string) []string {
	inner := make([]int, len(names))
	for i, name := range names {
		inner[i] = ansi.StringWidth(strings.TrimSpace(name+" "+numbers[i])) + 2
	}
	span := func(from, to int) int {
		w := inner[from] + 2
		for i := from + 1; i <= to; i++ {
			w += tabGap(i) + inner[i] + 2
		}
		return w
	}
	start := 0
	for start < m.selection.phase && span(start, m.selection.phase) > m.width {
		start++
	}
	outline, active, top, count := m.style(toneOutline), m.style(toneActive), m.style(toneActiveTop), m.style(toneDim)
	if m.loadErr != nil {
		active, top, count = m.faded(toneActive), m.faded(toneActiveTop), m.faded(toneDim)
	}
	var upper, middle, lower strings.Builder
	used := 0
	for i := start; i < len(names); i++ {
		if i > start {
			gap := tabGap(i)
			upper.WriteString(strings.Repeat(" ", gap))
			lower.WriteString(paint(strings.Repeat("─", gap), active...))
			if gap == 1 {
				middle.WriteString(m.tint("›", toneDim))
			} else {
				middle.WriteString(strings.Repeat(" ", gap))
			}
			used += gap
		}
		label := " " + paint(names[i], sgrBold)
		if i > 0 {
			label = " " + m.tint(names[i], phaseTone(m.tabPhases()[i-1]), sgrBold)
		}
		if numbers[i] != "" {
			label += " " + paint(numbers[i], count...)
		}
		edge, roof, floor := outline, outline, "┴"+strings.Repeat("─", inner[i])+"┴"
		if i == m.selection.phase {
			edge, roof, floor = active, top, "╯"+strings.Repeat(" ", inner[i])+"╰"
		}
		upper.WriteString(paint("╭"+strings.Repeat("─", inner[i])+"╮", roof...))
		middle.WriteString(paint("│", edge...) + label + " " + paint("│", edge...))
		lower.WriteString(paint(floor, active...))
		used += inner[i] + 2
	}
	lower.WriteString(paint(strings.Repeat("─", max(0, m.width-used)), active...))
	return []string{upper.String(), middle.String(), lower.String()}
}

// boardRows is one full-width list: a header for every status with cards
// on this page, in display order, followed by its cards unless the status
// is collapsed. The list scrolls to keep the selected row visible and
// counts the cut rows. View draws the board only from 8 rows, which leaves
// at least one row of space.
func (m *Model) boardRows(space int) []string {
	sections := m.sections()
	if len(sections) == 0 && m.query != "" {
		return []string{paint("no cards match “"+safe(m.query)+"”", sgrFaint)}
	}
	if len(sections) == 0 {
		return []string{paint("no cards on this page", sgrFaint)}
	}
	var rows []string
	focus := 0
	for _, s := range sections {
		if m.heading == s.status {
			focus = len(rows)
		}
		rows = append(rows, m.sectionHeader(s))
		if m.collapsed[s.status] {
			continue
		}
		for _, card := range s.cards {
			if m.selected(card) {
				focus = len(rows)
			}
			rows = append(rows, m.cardLine(card, s.statusLabel))
		}
	}
	return m.cutRows(rows, focus, space)
}

// cutRows is the window of space rows that keeps the row at focus visible.
// When the list is cut, its first or last row counts the rows above or
// below; a space too small for the counts is cut plainly.
func (m *Model) cutRows(rows []string, focus, space int) []string {
	if len(rows) <= space || space < 3 {
		start := max(0, focus-space+1)
		return rows[start:min(len(rows), start+space)]
	}
	if focus < space-1 {
		return append(slices.Clone(rows[:space-1]), m.more(len(rows)-space+1, "below · ↓"))
	}
	end, window := focus+1, space-1
	if end < len(rows) {
		window--
	}
	start := end - window
	out := append([]string{m.more(start, "above · ↑")}, rows[start:end]...)
	if end < len(rows) {
		out = append(out, m.more(len(rows)-end, "below · ↓"))
	}
	return out
}

// more is the dim row that counts the cut rows on one side of the list.
func (m *Model) more(n int, side string) string {
	return m.tint(fmt.Sprintf("… %d more %s", n, side), toneDim)
}

// sectionHeader is the glyph in its status tone, the bold status name (in
// the accent when the section holds the selection), its dim count on this
// page, a ▸ when collapsed and a rule to the edge. A selected collapsed
// header sits on the selection band like a card.
func (m *Model) sectionHeader(s section) string {
	count := fmt.Sprintf(" %d", len(s.cards))
	if m.collapsed[s.status] {
		count += " ▸"
	}
	head := s.glyph + " " + s.name + count
	rule := " " + strings.Repeat("─", max(0, m.width-ansi.StringWidth(head)-1))
	if m.heading == s.status {
		if m.loadErr != nil {
			return m.onBand(head + rule)
		}
		return m.onBand(head+rule, sgrBold)
	}
	name := paint(s.name, sgrBold)
	if slices.ContainsFunc(s.cards, m.selected) {
		name = m.tint(s.name, toneAccent, sgrBold)
	}
	glyph := s.glyph
	if s.tone != nil {
		glyph = m.tint(s.glyph, *s.tone)
	}
	return glyph + " " + name + m.tint(count, toneDim) + m.tint(rule, toneRule)
}

// cardLine is a 2-cell selection column, the attention gutter, the title
// and the right-aligned short task ID, after the phase word in its phase
// tone on the Overview tab. Titles are regular weight. The selected row
// sits on the selection band across the full width with the accent ▌ in
// its first cell, and is faint while the board is stale.
func (m *Model) cardLine(card boardCard, header statusLabel) string {
	id, phase, room := shortID(card.TaskID), "", m.width-14
	if m.selection.phase == 0 {
		w := m.phaseWidth()
		phase, room = phaseWord(card.phase, w)+"  ", room-w-2
	}
	// Scheduling and session markers share the title's space.
	scheduling := ansi.Truncate(m.cardSchedulingMark(card), max(0, room-12), "…")
	if scheduling != "" {
		scheduling += "  "
		room -= ansi.StringWidth(scheduling)
	}
	schedulingTone := toneWarning
	if card.Status == tracking.StatusFailed {
		schedulingTone = toneFailure
	}
	mark := m.boardSession(card.TaskID)
	if mark != "" {
		mark += "  "
		room -= ansi.StringWidth(mark)
	}
	var status statusLabel
	if label := m.cardStatus(card); label != header {
		status = label
		room -= ansi.StringWidth(status.glyph) + 1
	}
	gutter, title := "  ", ansi.Truncate(safe(card.Title), max(0, room), "…")
	if status.glyph != "" {
		title = status.glyph + " " + title
	}
	if card.Attention {
		gutter = "! "
	}
	pad := strings.Repeat(" ", max(0, m.width-4-ansi.StringWidth(title)-ansi.StringWidth(scheduling+mark+phase+id)))
	if m.selected(card) {
		return m.marker() + m.onBand(" "+gutter+title+pad+scheduling+mark+phase+id)
	}
	if card.Attention {
		gutter = m.tint("!", toneWarning, sgrBold) + " "
	}
	if status.tone != nil {
		title = m.tint(status.glyph, *status.tone) + strings.TrimPrefix(title, status.glyph)
	}
	if mark != "" {
		mark = m.tint(mark, toneSuccess)
	}
	if phase != "" {
		phase = m.tint(strings.TrimSuffix(phase, "  "), phaseTone(card.phase)) + "  "
	}
	marker := "  "
	if slices.ContainsFunc(m.cardRange, func(selected boardCard) bool { return selected.TaskID == card.TaskID }) {
		marker = "✓ "
	}
	return marker + gutter + title + pad + m.tint(scheduling, schedulingTone) + mark + phase + m.tint(id, toneDim)
}

// phaseWordCap is the most cells a card row's phase word takes; longer
// phase names end in an ellipsis.
const phaseWordCap = 12

// phaseWidth is the width of the Overview tab's phase column: the widest
// name among the flow's phases and the page's cards, up to phaseWordCap.
func (m *Model) phaseWidth() int {
	w := 0
	for _, phase := range m.tabPhases() {
		w = max(w, ansi.StringWidth(phaseName(phase)))
	}
	for _, card := range m.saved.all {
		w = max(w, ansi.StringWidth(phaseName(card.phase)))
	}
	return min(w, phaseWordCap)
}

// phaseWord is a phase name truncated and padded to w cells.
func phaseWord(phase tracking.Phase, w int) string {
	name := ansi.Truncate(phaseName(phase), w, "…")
	return name + strings.Repeat(" ", w-ansi.StringWidth(name))
}

// shortID is the leading characters of a task ID.
func shortID(id tracking.TaskID) string {
	return shortText(string(id))
}

// shortText is the leading idWidth characters of an identifier or revision.
func shortText(s string) string {
	return ansi.Truncate(safe(s), idWidth, "")
}

// boardMarker is the selection prefix of the project picker.
func boardMarker(selected bool) string {
	if selected {
		return paint("› ", sgrCyan)
	}
	return "  "
}

// metricRows shows project totals and, when expanded, the open phase's figures.
func (m *Model) metricRows() []string {
	report := m.saved.board.Metrics
	if report == nil {
		return []string{m.tint("Metrics unavailable", toneDim)}
	}
	if !report.CaughtUp {
		return []string{m.tint("Metrics catching up", toneDim)}
	}
	label := func(s string) string { return m.tint(s, toneDim) }
	figure := func(n uint64) string { return paint(fmt.Sprint(n), sgrBold) }
	v := report.MetricsValues
	var throughput, queued uint64
	for _, phase := range v.Phases {
		throughput += phase.Throughput
		queued += phase.QueuedAtEnd
	}
	exits := label("7d Phase exits ") + figure(throughput)
	queue := label("Queued ") + figure(queued)
	gaps := ""
	if v.HistoryGaps != 0 || v.ImportedTasks != 0 {
		gaps = "   " + m.tint("! gaps", toneWarning)
	}
	stale := ""
	if m.loadErr != nil {
		stale = "   " + m.tint("stale", toneWarning)
	}
	summary := exits + "   " + queue + gaps
	if !m.metricsOpen {
		tail := stale + "   " + m.keyHints("m", "metrics")
		if ansi.StringWidth(summary+tail) > m.width {
			summary = exits + gaps
		}
		return append([]string{summary + tail}, m.quotaWarnings()...)
	}
	window := label("to "+report.To.UTC().Format("Jan 02 15:04Z")) + stale + "   " + m.keyHints("m", "less")
	rows := []string{summary, window}
	if lead := v.LeadTime; lead.Samples != 0 {
		row := fmt.Sprintf("Lead time to %s · %s mean · %d measured", safe(string(v.DonePhase)),
			humanSeconds(lead.TotalSeconds/float64(lead.Samples)), lead.Samples)
		if lead.Unknown != 0 {
			row += fmt.Sprintf(" · %d unknown", lead.Unknown)
		}
		rows = append(rows, row)
	}
	focus := m.saved.board.Phase
	if m.selection.phase == 0 {
		focus = v.DonePhase
	}
	for _, phase := range v.Phases {
		if phase.Phase == focus {
			rows = append(rows, m.phaseMetricRows(phase)...)
			break
		}
	}
	if quota := m.quotaTable(); len(quota) != 0 {
		rows = append(append(rows, ""), quota...)
	}
	if tokens := m.tokenTable(); len(tokens) != 0 {
		rows = append(append(rows, ""), tokens...)
	}
	return rows
}

// phaseMetricRows are a phase's figures and the time its cards spent in
// each status. The phase row always names the phase the figures belong
// to; a status without time is not drawn.
func (m *Model) phaseMetricRows(phase tracking.PhaseMetrics) []string {
	rows := []string{fmt.Sprintf("%s · %s · %d exits · %d queued · autopilot %d runs / %d failures",
		safe(string(phase.Phase)), humanSeconds(phase.Seconds), phase.Throughput, phase.QueuedAtEnd, phase.AutopilotRuns, phase.AutopilotFailures)}
	if statuses := statusSeconds(phase.StatusSeconds); statuses != "" {
		rows = append(rows, m.tint(statuses, toneDim))
	}
	return rows
}

// statusSeconds names the statuses with time, in board order and then
// alphabetically, each with its humanised time.
func statusSeconds(seconds map[tracking.Status]float64) string {
	var parts []string
	add := func(status tracking.Status) {
		if s := seconds[status]; s > 0 {
			parts = append(parts, safe(string(status))+" "+humanSeconds(s))
		}
	}
	for _, l := range boardStatuses {
		add(l.status)
	}
	for _, status := range slices.Sorted(maps.Keys(seconds)) {
		if !slices.ContainsFunc(boardStatuses, func(l statusLabel) bool { return l.status == status }) {
			add(status)
		}
	}
	return strings.Join(parts, "  ")
}

// humanSeconds reads a duration in seconds as 1d 02h, 2h 05m, 1m 32s, 32s
// or <1s.
func humanSeconds(seconds float64) string {
	d := time.Duration(seconds * float64(time.Second))
	switch {
	case d >= 24*time.Hour:
		return fmt.Sprintf("%dd %02dh", d/(24*time.Hour), d%(24*time.Hour)/time.Hour)
	case d >= time.Hour:
		return fmt.Sprintf("%dh %02dm", d/time.Hour, d%time.Hour/time.Minute)
	case d >= time.Minute:
		return fmt.Sprintf("%dm %02ds", d/time.Minute, d%time.Minute/time.Second)
	case d >= time.Second:
		return fmt.Sprintf("%ds", d/time.Second)
	}
	return "<1s"
}

// The open metrics tables share one grid: a label column, then figures
// right-aligned in columns of equal width.
const (
	tableLabel  = 26
	tableColumn = 9
)

// tableRow pads a plain label and right-aligns already painted cells.
func (m *Model) tableRow(name string, cells ...string) string {
	row := name + strings.Repeat(" ", max(tableLabel-ansi.StringWidth(name), 0))
	for _, cell := range cells {
		row += strings.Repeat(" ", max(tableColumn-ansi.StringWidth(cell), 1)) + cell
	}
	return row
}

func safe(input string) string {
	return safeLimit(input, 256)
}

func safeLimit(input string, limit int) string {
	var out strings.Builder
	count := 0
	for _, r := range input {
		if count == limit {
			break
		}
		switch {
		case unicode.IsControl(r), unicode.Is(unicode.Zl, r), unicode.Is(unicode.Zp, r):
			r = ' '
		case unicode.Is(unicode.Cf, r) && r != '‌' && r != '‍':
			continue
		}
		out.WriteRune(r)
		count++
	}
	return out.String()
}
