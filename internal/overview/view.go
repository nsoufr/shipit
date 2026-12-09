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
var statusNames = []string{"Queued", "Running", "Waiting for user", "Blocked", "Failed", "Complete"}

// stripRows is the selected-card strip pinned to the bottom of the board:
// a rule, the card title, its summary and the key hints.
const stripRows = 4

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
	lines = append(lines, m.metricRows()...)
	if m.height >= 16 {
		lines = append(lines, "")
	}
	if m.hasData {
		lines = append(lines, m.boardRows(m.height-len(lines)-stripRows)...)
	}
	return append(fill(lines, m.height-stripRows), m.selectedStrip()...)
}

// selectedStrip describes the selected card below the columns.
func (m *Model) selectedStrip() []string {
	title, summary := "", ""
	if m.hasData {
		title = paint("No card selected", sgrFaint)
	}
	if i := slices.IndexFunc(m.saved.board.Cards, func(card tracking.OverviewCard) bool { return card.TaskID == m.card }); i >= 0 {
		card := m.saved.board.Cards[i]
		status := string(card.Status)
		if index := slices.Index(statuses, card.Status); index >= 0 {
			status = statusNames[index]
		}
		title = paint(safe(card.Title), sgrBold) + paint(fmt.Sprintf("  %s · rev %d · %s", safe(string(card.TaskID)), card.Revision, status), sgrFaint)
		summary = paint(safe(card.Summary), sgrFaint)
	}
	return []string{paint(strings.Repeat("─", m.width), sgrFaint), title, summary,
		hints("?", "keys", "⏎", "details", "i", "inbox", "q", "quit")}
}

// tabs labels every phase with its whole-project count when the daemon
// supplied one. Labels never change with the selection, so the row keeps
// its width. Counts belong to the displayed snapshot: they are absent while
// the current request has no data and faint, like the board, when stale.
func (m *Model) tabs() string {
	counts := m.counts
	if !m.hasData {
		counts = nil
	}
	selected := []sgr{sgrReverse, sgrBold}
	if m.loadErr != nil {
		selected = []sgr{sgrReverse, sgrFaint}
	}
	labels := make([]string, len(phases))
	for i, name := range phaseNames {
		labels[i] = " " + name + " "
		if n, ok := counts[phases[i]]; ok {
			labels[i] = fmt.Sprintf(" %s %d ", name, n)
		}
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

func (m *Model) boardRows(space int) []string {
	if space <= 0 {
		return nil
	}
	if len(m.saved.board.Cards) == 0 {
		return []string{paint("no cards on this page", sgrFaint)}
	}
	count := clamp((m.width+3)/29, 1, len(statuses))
	start := clamp(m.column-count+1, 0, len(statuses)-count)
	width := (m.width - 3*(count-1)) / count
	columns := make([][]string, count)
	for i, status := range statuses[start : start+count] {
		index := start + i
		cards := m.cards(status)
		hiddenLeft, hiddenRight := 0, 0
		if i == 0 {
			hiddenLeft = start
		}
		if i == count-1 {
			hiddenRight = len(statuses) - start - count
		}
		columns[i] = []string{columnHeader(statusNames[index], len(cards), index == m.column, hiddenLeft, hiddenRight, width),
			paint(strings.Repeat("─", width), sgrFaint)}
		if len(cards) == 0 {
			columns[i] = append(columns[i], paint("— empty", sgrFaint))
		}
		visible := max(0, space-2)
		focus := slices.IndexFunc(cards, func(card tracking.OverviewCard) bool { return card.TaskID == m.card })
		first := max(0, focus-visible+1)
		for _, card := range cards[min(len(cards), first):min(len(cards), first+visible)] {
			columns[i] = append(columns[i], m.cardLine(card, width))
		}
	}
	separator := paint(" │ ", sgrFaint)
	rows := make([]string, 0, space)
	for row := range space {
		cells := make([]string, count)
		hasContent := false
		for col, column := range columns {
			if row < len(column) {
				cells[col] = ansi.Truncate(column[row], width, "…")
				hasContent = true
			}
			cells[col] += strings.Repeat(" ", width-ansi.StringWidth(cells[col]))
		}
		if !hasContent {
			break
		}
		rows = append(rows, strings.Join(cells, separator))
	}
	return rows
}

// columnHeader shows the status name and its count on this page, with
// faint markers for status columns hidden to either side.
func columnHeader(name string, count int, focused bool, hiddenLeft, hiddenRight, width int) string {
	left, right, total := "", "", fmt.Sprintf(" %d", count)
	if hiddenLeft > 0 {
		left = fmt.Sprintf("‹%d ", hiddenLeft)
	}
	if hiddenRight > 0 {
		right = fmt.Sprintf("%d›", hiddenRight)
	}
	room := width - ansi.StringWidth(left+total+right)
	if right != "" {
		room--
	}
	style := []sgr{sgrBold}
	if focused {
		style = append(style, sgrCyan)
	}
	text := paint(left, sgrFaint) + paint(ansi.Truncate(name, max(0, room), "…"), style...) + paint(total, sgrFaint)
	if right != "" {
		text += strings.Repeat(" ", max(1, width-ansi.StringWidth(text)-ansi.StringWidth(right))) + paint(right, sgrFaint)
	}
	return text
}

// cardLine is the selection marker, the attention gutter and the title.
func (m *Model) cardLine(card tracking.OverviewCard, width int) string {
	selected := card.TaskID == m.card
	gutter := "  "
	if card.Attention {
		gutter = paint("!", sgrBold, sgrYellow) + " "
	}
	title := ansi.Truncate(safe(card.Title), max(0, width-4), "…")
	if selected {
		title = paint(title, sgrBold)
	}
	return boardMarker(selected) + gutter + title
}

// boardMarker is the selection prefix of board cards and the project picker.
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
