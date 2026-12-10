package overview

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/contribyard/shipit/internal/daemon"
	"github.com/contribyard/shipit/internal/tracking"
)

var phaseNames = []string{"Backlog", "Shaping", "Build", "QA", "Ship", "TAD"}

// stripRows is the selected-card strip pinned to the bottom of the board:
// a rule, the card identity with its summary, its actions and the key hints.
const stripRows = 4

// idWidth is the number of task ID characters shown on rows and the strip.
const idWidth = 8

func (m *Model) View() tea.View {
	var lines []string
	switch {
	case m.width < 20 || m.height < 8:
		lines = []string{"Terminal too small", "q Quit"}
	case m.help:
		lines = m.helpView()
	case len(m.details) != 0:
		lines = m.detailView()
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
	v.DisableBracketedPasteMode = len(m.details) == 0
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
		return paint("✕ daemon disconnected", sgrRed) + paint(stale, sgrFaint)
	case errors.Is(m.loadErr, tracking.ErrNotFound):
		return paint("✕ project is not registered", sgrRed)
	case m.loadErr != nil:
		return paint("✕ snapshot unavailable", sgrRed) + paint(stale, sgrFaint)
	case !m.hasData:
		return paint("Loading…", sgrFaint)
	case m.selection.owner == "":
		return paint("●", sgrGreen) + paint(" live", sgrFaint)
	default:
		return paint("●", sgrGreen) + paint(" live · as of "+m.saved.board.At.UTC().Format("15:04:05")+"Z", sgrFaint)
	}
}

// hints renders key/label pairs with bold keys and faint labels.
func hints(pairs ...string) string {
	parts := make([]string, 0, len(pairs)/2)
	for i := 0; i+1 < len(pairs); i += 2 {
		parts = append(parts, paint(pairs[i], sgrBold)+" "+paint(pairs[i+1], sgrFaint))
	}
	return strings.Join(parts, "  ")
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
	lines := []string{m.header("Shipit  /  "+safe(m.saved.board.Name), m.saved.board.Next != ""), m.tabs()}
	if m.searching || m.query != "" {
		lines = append(lines, m.searchLine())
	}
	lines = append(lines, m.metricRows()...)
	if m.height >= 16 {
		lines = append(lines, "")
	}
	if m.hasData {
		lines = append(lines, m.boardRows(m.height-len(lines)-stripRows)...)
	}
	return append(fill(lines, m.height-stripRows), m.selectedStrip()...)
}

// searchLine shows the query of the current tab, a cursor while the input
// has focus, and how many of the tab's cards on this page match.
func (m *Model) searchLine() string {
	line := paint("/", sgrBold, sgrCyan) + " " + safe(m.query)
	keys := hints("^F", "edit", "Esc", "clear")
	if m.searching {
		line += paint(" ", sgrReverse)
		keys = hints("⏎", "keep", "Esc", "clear")
	}
	if m.hasData {
		scope := "Overview"
		if m.selection.phase > 0 {
			scope = phaseNames[m.selection.phase-1]
		}
		line += "  " + paint(fmt.Sprintf("%d of %d in %s", len(m.sequence()), len(m.cards()), scope), sgrFaint)
	}
	return line + "   " + keys
}

// selectedStrip describes the selected card or collapsed status below the
// list, with the keys that act on it. On the Overview tab it also names
// the card's phase.
func (m *Model) selectedStrip() []string {
	line := ""
	if m.hasData {
		line = paint("No card selected", sgrFaint)
	}
	keys := []string{"?", "keys", "⏎", "details", "space", "fold", "^F", "search", "i", "inbox", "q", "quit"}
	if i := slices.IndexFunc(m.sections(), m.holds); i >= 0 && m.heading != "" {
		s := m.sections()[i]
		line = paint(fmt.Sprintf("%s · %d collapsed", s.name, len(s.cards)), sgrFaint)
		keys = []string{"?", "keys", "⏎", "expand", "^F", "search", "i", "inbox", "q", "quit"}
	}
	cards := m.cards()
	if i := slices.IndexFunc(cards, m.selected); i >= 0 {
		card := cards[i]
		status := safe(string(card.Status))
		if index := slices.IndexFunc(boardStatuses, func(l statusLabel) bool { return l.status == card.Status }); index >= 0 {
			status = boardStatuses[index].name
		}
		identity := shortID(card.TaskID)
		if m.selection.phase == 0 {
			identity += " · " + phaseName(card.phase)
		}
		line = paint(fmt.Sprintf("%s · rev %d · %s", identity, card.Revision, status), sgrFaint)
		if summary := safe(card.Summary); summary != "" {
			line += "  " + summary
		}
	}
	// The dispatch keys lead while the selected card offers them.
	actions := m.boardActions()
	if actions != "" {
		lead := []string{"c", "prompt"}
		if phaseSkills[dispatchPhase(m.cardPhase)].skill != "" {
			lead = []string{"s", "run skill", "c", "prompt"}
		}
		keys = append(lead, keys...)
	}
	return []string{paint(strings.Repeat("─", m.width), sgrFaint), line, actions, hints(keys...)}
}

// tabs labels the Overview and every phase with its whole-project count
// when the daemon supplied one; the Overview count is every phase's cards.
// Labels never change with the selection, so the row keeps its width.
// Counts belong to the displayed snapshot: they are absent while the
// current request has no data and faint, like the board, when stale.
func (m *Model) tabs() string {
	counts := m.counts
	if !m.hasData {
		counts = nil
	}
	selected := []sgr{sgrReverse, sgrBold}
	if m.loadErr != nil {
		selected = []sgr{sgrReverse, sgrFaint}
	}
	labels := []string{" Overview "}
	total := 0
	for i, name := range phaseNames {
		label := " " + name + " "
		if n, ok := counts[phases[i]]; ok {
			label = fmt.Sprintf(" %s %d ", name, n)
			total += n
		}
		labels = append(labels, label)
	}
	if len(counts) != 0 {
		labels[0] = fmt.Sprintf(" Overview %d ", total)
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

// boardRows is one full-width list: a header for every status with cards
// on this page, in display order, followed by its cards unless the status
// is collapsed. The list scrolls to keep the selected row visible. View draws the board only from 8 rows,
// which leaves at least one row of space.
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
			rows = append(rows, m.cardLine(card))
		}
	}
	start := max(0, focus-space+1)
	return rows[start:min(len(rows), start+space)]
}

// sectionHeader is the glyph, the bold status name (cyan when the section
// holds the selection), its count on this page, a ▸ when collapsed and a
// rule to the edge. A selected collapsed header is reversed like a card.
func (m *Model) sectionHeader(s section) string {
	count := fmt.Sprintf(" %d", len(s.cards))
	if m.collapsed[s.status] {
		count += " ▸"
	}
	if m.heading == s.status {
		style := []sgr{sgrReverse, sgrBold}
		if m.loadErr != nil {
			style = []sgr{sgrReverse, sgrFaint}
		}
		head := s.glyph + " " + s.name + count
		return paint(head+" "+strings.Repeat("─", max(0, m.width-ansi.StringWidth(head)-1)), style...)
	}
	name := []sgr{sgrBold}
	if slices.ContainsFunc(s.cards, m.selected) {
		name = append(name, sgrCyan)
	}
	head := paint(s.glyph, s.style...) + " " + paint(s.name, name...) + paint(count, sgrFaint)
	return head + paint(" "+strings.Repeat("─", max(0, m.width-ansi.StringWidth(head)-1)), sgrFaint)
}

// cardLine is a 2-cell selection column, the attention gutter, the title
// and the right-aligned short task ID, after the phase on the Overview tab.
// The selected row is reversed across the full width, and faint like the
// selected tab while the board is stale.
func (m *Model) cardLine(card boardCard) string {
	id, room := shortID(card.TaskID), m.width-14
	if m.selection.phase == 0 {
		id, room = fmt.Sprintf("%-7s  %s", phaseName(card.phase), id), room-9
	}
	// A running harness session shows before the ID.
	mark := m.boardSession(card.TaskID)
	if mark != "" {
		mark += "  "
		room -= ansi.StringWidth(mark)
	}
	gutter, title := "  ", ansi.Truncate(safe(card.Title), max(0, room), "…")
	if card.Attention {
		gutter = "! "
	}
	pad := strings.Repeat(" ", max(0, m.width-4-ansi.StringWidth(title)-ansi.StringWidth(mark+id)))
	if m.selected(card) {
		style := []sgr{sgrReverse, sgrBold}
		if m.loadErr != nil {
			style = []sgr{sgrReverse, sgrFaint}
		}
		return paint("  "+gutter+title+pad+mark+id, style...)
	}
	if card.Attention {
		gutter = paint("!", sgrBold, sgrYellow) + " "
	}
	if mark != "" {
		mark = paint(mark, sgrGreen)
	}
	return "  " + gutter + title + pad + mark + paint(id, sgrFaint)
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

func (m *Model) metricRows() []string {
	report := m.saved.board.Metrics
	if report == nil {
		return []string{paint("Metrics unavailable", sgrFaint)}
	}
	if !report.CaughtUp {
		return []string{paint("Metrics catching up", sgrFaint)}
	}
	label := func(s string) string { return paint(s, sgrFaint) }
	figure := func(format string, args ...any) string { return paint(fmt.Sprintf(format, args...), sgrBold) }
	v := report.MetricsValues
	gaps := v.History.ImportedTasks != 0 || v.History.WorkflowGaps != 0 || v.History.LegacyAggregateReceipts != 0 ||
		v.Monitoring.SetupGapWindows != 0 || v.Monitoring.UnknownWindowEligibility != 0
	stale := ""
	if m.loadErr != nil {
		stale = "  " + paint("stale", sgrYellow)
	}
	tad := label("TAD ") + figure("%d/%d", v.Monitoring.Covered, v.Monitoring.Due)
	wip := label("WIP ") + figure("%d", v.Implementation.WIPAtEnd)
	if !m.metricsOpen {
		row := label("Delivered ") + figure("%d·%d·%d", v.Implementation.Delivered, v.AggregateParents.Delivered, v.ExternalPRReviews.Delivered) +
			"  " + wip + "  " + tad
		if gaps {
			row += "  " + paint("! gaps", sgrYellow)
		}
		return []string{row + stale + "   " + hints("m", "more")}
	}
	deploys := label("Deploys ") + figure("%d", v.Deployments.Actual)
	if n := v.Deployments.ObservedWithoutActual; n != 0 {
		deploys += label(fmt.Sprintf(" +%d untimed", n))
	}
	flow := label("7d  Delivered ") + figure("%d", v.Implementation.Delivered) + label(" impl · ") +
		figure("%d", v.AggregateParents.Delivered) + label(" parent · ") + figure("%d", v.ExternalPRReviews.Delivered) + label(" PR") +
		"   " + wip + "   " + deploys + "   " + tad
	if gaps {
		flow += "   " + paint("! evidence gaps", sgrYellow)
	}
	window := label("to "+report.To.UTC().Format("Jan 02 15:04Z")) + stale + "   " + hints("m", "less")
	return []string{flow, window}
}

func safe(input string) string {
	var out strings.Builder
	count := 0
	for _, r := range input {
		if count == 256 {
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
