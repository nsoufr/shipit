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

func (m *Model) View() tea.View {
	var lines []string
	switch {
	case m.width < 20 || m.height < 8:
		lines = []string{"Terminal too small", "q Quit"}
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

func (m *Model) connection() string {
	switch {
	case errors.Is(m.loadErr, daemon.ErrUnavailable):
		return "Daemon disconnected"
	case errors.Is(m.loadErr, tracking.ErrNotFound):
		return "Project is not registered"
	case m.loadErr != nil:
		return "Snapshot unavailable"
	case !m.hasData:
		return "Loading…"
	default:
		return ""
	}
}

func (m *Model) projectView() []string {
	lines := []string{"Shipit  /  Projects", "↑↓ Choose · Enter Open · PgUp/PgDn Pages · r Refresh · q Quit"}
	if connection := m.connection(); connection != "" {
		lines = append(lines, connection)
		if m.hasData {
			lines = append(lines, "Showing stale project list")
		}
	}
	if !m.hasData {
		return lines
	}
	lines = append(lines, pageLabel(len(m.pages), m.saved.projects.NextCursor != "", len(m.saved.projects.Items) == 0))
	if items := m.saved.projects.Items; len(items) != 0 {
		focus := slices.IndexFunc(items, func(item tracking.Project) bool { return item.ID == m.project })
		space := m.height - len(lines)
		start := max(0, focus-space+1)
		for _, item := range items[start:min(len(items), start+space)] {
			lines = append(lines, marker(item.ID == m.project)+safe(item.Name)+"  ·  "+string(item.ID[:12]))
		}
	} else if len(m.pages) == 0 && m.saved.projects.NextCursor == "" {
		lines = append(lines, "No registered projects")
	}
	return lines
}

func (m *Model) boardView() []string {
	name := safe(m.saved.board.Name)
	lines := []string{"Shipit  /  " + name, m.tabs()}
	lines = append(lines, metricLines(m.saved.board.Metrics, m.loadErr != nil, m.height >= 10)...)
	if connection := m.connection(); connection != "" {
		if m.hasData {
			connection += " · showing stale board"
		}
		lines = append(lines, connection)
	}
	if !m.hasData {
		return append(lines, "p Projects · r Refresh · q Quit")
	}
	lines = append(lines, pageLabel(len(m.pages), m.saved.board.Next != "", len(m.saved.board.Cards) == 0))
	// Reserve the final two rows for the selected card and controls.
	lines = append(lines, m.boardRows(m.height-len(lines)-2)...)
	detail := "No card selected"
	if i := slices.IndexFunc(m.saved.board.Cards, func(card tracking.OverviewCard) bool { return card.TaskID == m.card }); i >= 0 {
		card := m.saved.board.Cards[i]
		detail = safe(card.Title)
		if card.Summary != "" {
			detail = safe(card.Summary) + "  ·  " + detail
		}
	}
	controls := "Tab/Shift-Tab Phase · ←→ Column · ↑↓ Card · Enter Details · i Inbox · PgUp/PgDn Pages · p Projects · r Refresh · q Quit"
	if m.width < 92 {
		controls = "Tab ←→ ↑↓ Enter Details · i Inbox · p r q"
	}
	return append(lines, detail, controls)
}

func (m *Model) tabs() string {
	tabs := slices.Clone(phaseNames)
	tabs[m.selection.phase] = "[" + tabs[m.selection.phase] + "]"
	start := 0
	for start < m.selection.phase && ansi.StringWidth(strings.Join(tabs[start:m.selection.phase+1], "  ")) > m.width {
		start++
	}
	return strings.Join(tabs[start:], "  ")
}

func pageLabel(index int, more, empty bool) string {
	line := fmt.Sprintf("Page %d", index+1)
	if empty {
		line += " · no cards on this page"
	}
	if more {
		line += " · more on PgDn"
	}
	return line
}

func (m *Model) boardRows(space int) []string {
	count := clamp((m.width+3)/20, 1, len(statuses))
	start := clamp(m.column-count+1, 0, len(statuses)-count)
	width := (m.width - 3*(count-1)) / count
	columns := make([][]string, count)
	for i, status := range statuses[start : start+count] {
		index := start + i
		cards := m.cards(status)
		columns[i] = []string{fmt.Sprintf("%s%s %d", marker(index == m.column), statusNames[index], len(cards))}
		focus := slices.IndexFunc(cards, func(card tracking.OverviewCard) bool { return card.TaskID == m.card })
		first := max(0, focus-space+2)
		for _, card := range cards[min(len(cards), first):min(len(cards), max(first, first+space-1))] {
			title := safe(card.Title)
			if card.Attention {
				title = "! " + title
			}
			columns[i] = append(columns[i], marker(card.TaskID == m.card)+title)
		}
	}
	rows := make([]string, 0, max(0, space))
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
		rows = append(rows, strings.Join(cells, " │ "))
	}
	return rows
}

func marker(selected bool) string {
	if selected {
		return "> "
	}
	return "  "
}

func metricLines(report *tracking.MetricsReport, stale, expanded bool) []string {
	if report == nil {
		return []string{"Metrics unavailable"}
	}
	if !report.CaughtUp {
		return []string{"Metrics catching up"}
	}
	state := "7d UTC"
	if stale {
		state += " stale"
	}
	v := report.MetricsValues
	flow := fmt.Sprintf("%s to %s · Delivered impl %d / parent %d / ext PR %d · WIP impl %d",
		state, report.To.UTC().Format("Jan 02 15:04Z"), v.Implementation.Delivered, v.AggregateParents.Delivered,
		v.ExternalPRReviews.Delivered, v.Implementation.WIPAtEnd)
	delivery := fmt.Sprintf("Deploys %d actual / %d observed without time · TAD %d/%d covered",
		v.Deployments.Actual, v.Deployments.ObservedWithoutActual, v.Monitoring.Covered, v.Monitoring.Due)
	if v.History.ImportedTasks != 0 || v.History.WorkflowGaps != 0 || v.History.LegacyAggregateReceipts != 0 ||
		v.Monitoring.SetupGapWindows != 0 || v.Monitoring.UnknownWindowEligibility != 0 {
		delivery += " · evidence gaps"
	}
	if expanded {
		return []string{flow, delivery}
	}
	return []string{flow + " · " + delivery}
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
		case unicode.Is(unicode.Cf, r) && r != '\u200c' && r != '\u200d':
			continue
		}
		out.WriteRune(r)
		count++
	}
	return out.String()
}
