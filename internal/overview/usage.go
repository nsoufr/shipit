package overview

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/usage"
)

// UsageReader reads the project's harness token usage over the overview's
// 30-day window and the account's quota windows at now. It records nothing.
type UsageReader func(ctx context.Context, owner project.ID, now time.Time) (usage.Report, error)

const (
	// usageRefresh is how long a usage report stands before the next
	// board refresh reads it again.
	usageRefresh = time.Minute
	// usageTimeout bounds one read of the daemon and the harness stores.
	usageTimeout = 30 * time.Second
	quotaBar     = 20
)

// SetUsage supplies the usage reader and the quota percentage, from 1 to
// 100, at which the collapsed metrics warn. Without a reader the overview
// shows no quota or token figures.
func (m *Model) SetUsage(read UsageReader, threshold int) {
	m.usageRead, m.quotaThreshold = read, threshold
}

type usageLoaded struct {
	owner  project.ID
	at     time.Time
	report usage.Report
	err    error
}

func (m *Model) now() time.Time {
	if m.clock != nil {
		return m.clock()
	}
	return time.Now()
}

// loadUsage reads the open project's usage when it has none for this
// project or the last read is older than usageRefresh.
func (m *Model) loadUsage() tea.Cmd {
	owner, now := m.selection.owner, m.now()
	if m.usageRead == nil || owner == "" || m.usageInFlight ||
		m.usageOwner == owner && now.Sub(m.usageAt) < usageRefresh {
		return nil
	}
	m.usageInFlight = true
	read := m.usageRead
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(m.ctx, usageTimeout)
		defer cancel()
		report, err := read(ctx, owner, now)
		return usageLoaded{owner: owner, at: now, report: report, err: err}
	}
}

func (m *Model) acceptUsage(msg usageLoaded) tea.Cmd {
	m.usageInFlight = false
	if msg.owner != m.selection.owner {
		return m.loadUsage()
	}
	if m.usageOwner != msg.owner {
		m.usage = nil
	}
	m.usageOwner, m.usageAt, m.usageErr = msg.owner, msg.at, msg.err
	if msg.err == nil {
		m.usage = &msg.report
	}
	return nil
}

// quotaWarnings are the collapsed rows of harnesses at or over the
// threshold, most used first. A narrow row keeps its percentage.
func (m *Model) quotaWarnings() []string {
	if m.usage == nil {
		return nil
	}
	var rows []string
	for _, w := range m.usage.Warnings(float64(m.quotaThreshold)) {
		head := m.tint("!", toneWarning, sgrBold) + " " + usage.HarnessName(w.Harness) + " " + w.Window + " quota " +
			m.tint(usage.FormatPercent(w.UsedPercent), toneWarning, sgrBold)
		tail := " · resets in " + usage.FormatDuration(w.ResetsAt.Sub(m.usage.Quota.AsOf))
		if w.Stale {
			tail += " · seen " + usage.FormatDuration(m.usage.Quota.AsOf.Sub(w.ObservedAt)) + " ago"
		}
		row := head + m.tint(tail, toneDim)
		if ansi.StringWidth(row) > m.width {
			row = head
		}
		rows = append(rows, row)
	}
	return rows
}

// quotaTable is the open Quota table: one row per harness that reported a
// window, with a 20-cell bar, the percentage used and the time to reset of
// each window. A window without a current report reads unknown and has no
// bar; when no harness reported one, a single row says so.
func (m *Model) quotaTable() []string {
	switch {
	case m.usage == nil && m.usageErr != nil:
		return []string{m.tint("Quota and tokens unavailable", toneDim)}
	case m.usage == nil:
		return nil
	}
	label := func(s string) string { return m.tint(s, toneDim) }
	// Quota is the harness account's, whatever project is open.
	rows := []string{strings.TrimRight(fmt.Sprintf("%-16s", "Quota · account")+m.quotaCell(label("5h window"), label("used"), label("resets"))+
		m.quotaCell(label("Week"), label("used"), label("resets")), " ")}
	for _, q := range m.usage.Quota.Harnesses {
		if !slices.ContainsFunc(q.Windows, func(w usage.QuotaWindow) bool { return w.UsedPercent != nil }) {
			continue
		}
		row := fmt.Sprintf("%-16s", usage.HarnessName(q.Harness))
		var seen time.Time
		for _, w := range q.Windows {
			row += m.quotaWindow(w)
			if w.State == usage.Stale && (seen.IsZero() || w.ObservedAt.Before(seen)) {
				seen = w.ObservedAt
			}
		}
		if !seen.IsZero() {
			row += label("seen " + usage.FormatDuration(m.usage.Quota.AsOf.Sub(seen)) + " ago")
		}
		rows = append(rows, strings.TrimRight(row, " "))
	}
	if len(rows) == 1 {
		return []string{label("Quota not reported yet · refreshes every minute")}
	}
	return rows
}

// quotaCell lays out one window: the bar, the percentage right-aligned and
// the reset time.
func (m *Model) quotaCell(bar, used, resets string) string {
	pad := func(s string, width int) string { return s + strings.Repeat(" ", max(width-ansi.StringWidth(s), 0)) }
	return pad(bar, quotaBar+3) + strings.Repeat(" ", max(4-ansi.StringWidth(used), 0)) + used + "   " + pad(resets, 11)
}

func (m *Model) quotaWindow(w usage.QuotaWindow) string {
	if w.UsedPercent == nil {
		return m.quotaCell(m.tint("unknown", toneDim), "", "")
	}
	percent := *w.UsedPercent
	filled := min(int(percent*quotaBar/100), quotaBar)
	if percent > 0 && filled == 0 {
		filled = 1
	}
	fill, figure := strings.Repeat("█", filled), usage.FormatPercent(percent)
	if percent >= float64(m.quotaThreshold) {
		fill, figure = m.tint(fill, toneWarning), m.tint(figure, toneWarning, sgrBold)
	}
	bar := fill + m.tint(strings.Repeat("░", quotaBar-filled), toneRule)
	return m.quotaCell(bar, figure, "in "+usage.FormatDuration(w.ResetsAt.Sub(m.usage.Quota.AsOf)))
}

// tokenTable shows tokens by vendor and model on the throughput grid.
// Vendor rows carry a bold total; model rows are indented and dim, and a
// vendor with one model has no model row.
func (m *Model) tokenTable() []string {
	if m.usage == nil {
		return nil
	}
	t := m.usage.Tokens
	label := func(s string) string { return m.tint(s, toneDim) }
	rows := []string{m.tableRow("Tokens · 30d · "+usage.FormatCount(t.Sum)+" total",
		label("in"), label("out"), label("cache"), label("total"), label("share"))}
	cells := func(c usage.Counts, sum int64) []string {
		return []string{usage.FormatCount(c.Input), usage.FormatCount(c.Output), usage.FormatCount(c.CacheRead),
			usage.FormatCount(sum), usage.Share(sum, t.Sum)}
	}
	for _, v := range t.Vendors {
		c := cells(v.Counts, v.Sum)
		c[3] = paint(c[3], sgrBold)
		rows = append(rows, m.tableRow(v.Name, c...))
		if len(v.Models) < 2 {
			continue
		}
		for _, model := range v.Models {
			rows = append(rows, m.tint(m.tableRow("  "+fitLabel(model.Name), cells(model.Counts, model.Sum)...), toneDim))
		}
	}
	if len(t.Vendors) == 0 {
		rows = append(rows, label("No task-attributed harness tokens in the window"))
	}
	if s := t.Sources; s.Malformed+s.Oversized+s.Skipped != 0 || s.Truncated {
		note := fmt.Sprintf("skipped %d malformed, %d oversized, %d files", s.Malformed, s.Oversized, s.Skipped)
		if s.Truncated {
			note += "; a read bound was reached"
		}
		rows = append(rows, label(note))
	}
	return rows
}

// fitLabel cuts a model name to the indented label column.
func fitLabel(name string) string {
	if width := tableLabel - 3; ansi.StringWidth(name) > width {
		return ansi.Truncate(name, width, "…")
	}
	return name
}
