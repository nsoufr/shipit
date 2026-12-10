package overview

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/tracking"
	"github.com/contribyard/shipit/internal/usage"
)

// usageNow is the board fixture's metrics end.
var usageNow = time.Date(2026, 12, 9, 15, 4, 0, 0, time.UTC)

func usageRecord(harness, id, model string, in, out, cache int64) usage.Record {
	return usage.Record{Harness: harness, ID: id, Model: model, At: usageNow.Add(-time.Hour),
		Counts: usage.Counts{Input: in, Output: out, CacheRead: cache}}
}

func usageWindow(harness, window string, used float64, resets, seen time.Duration) usage.Observation {
	return usage.Observation{Harness: harness, Window: window, UsedPercent: used, ResetsAt: usageNow.Add(resets), At: usageNow.Add(-seen)}
}

// handoffUsage carries the handoff's example figures.
func handoffUsage(codexWeek float64) usage.Report {
	const k = 100_000
	return usage.Build(usage.Input{From: usageNow.Add(-30 * 24 * time.Hour), To: usageNow, Now: usageNow,
		Records: []usage.Record{
			usageRecord(usage.Claude, "msg_opus", "claude-opus-5-5", 21*k, 9*k, 248*k),
			usageRecord(usage.Claude, "msg_sonnet", "claude-sonnet-5-5", 14*k, 6*k, 114*k),
			usageRecord(usage.Codex, "resp_codex", "gpt-5-codex", 18*k, 7*k, 144*k),
		},
		Observations: []usage.Observation{
			usageWindow(usage.Claude, usage.FiveHour, 52, 66*time.Minute, time.Minute),
			usageWindow(usage.Claude, usage.Week, 31, 4*24*time.Hour, time.Minute),
			usageWindow(usage.Codex, usage.FiveHour, 18, 151*time.Minute, time.Minute),
			usageWindow(usage.Codex, usage.Week, codexWeek, 53*time.Hour, time.Minute),
		}})
}

// usageBoard is the desktop board with a usage reader that returns report.
func usageBoard(t *testing.T, p Palette, report usage.Report, threshold int) (*Model, *int) {
	t.Helper()
	m := desktopBoard(t, throughputSnapshot())
	m.SetPalette(p)
	calls := 0
	m.SetUsage(func(_ context.Context, got project.ID, now time.Time) (usage.Report, error) {
		calls++
		if got != owner || !now.Equal(usageNow) {
			return usage.Report{}, fmt.Errorf("read %s at %v", got, now)
		}
		return report, nil
	}, threshold)
	m.clock = func() time.Time { return usageNow }
	_, _ = m.Update(tea.WindowSizeMsg{Width: 120, Height: 29})
	m.Update(m.loadUsage()())
	return m, &calls
}

func TestQuotaWarningRowsAtTheThreshold(t *testing.T) {
	for _, c := range []struct {
		used float64
		want string
	}{
		{79.9, ""},
		{80, "! Codex week quota 80% · resets in 2d 5h"},
		{80.1, "! Codex week quota 80% · resets in 2d 5h"},
	} {
		m, _ := usageBoard(t, PaletteANSI16, handoffUsage(c.used), 80)
		_, plain := screen(t, m)
		equal(t, plain[2], "7d Delivered 3 impl · 1 parent · 0 PR   WIP 4   TAD 3/4   ! gaps   m quota, throughput, tokens")
		if c.want == "" {
			equal(t, plain[3], "")
			continue
		}
		equal(t, plain[3], c.want)
		equal(t, plain[4], "")
	}

	// One row per harness over the threshold, most used first; a stale
	// report shows its age, and a narrow row keeps its percentage.
	report := handoffUsage(86)
	report.Quota.Harnesses[0].Windows[0] = usage.QuotaWindow{Window: usage.FiveHour, State: usage.Stale, UsedPercent: figure(91),
		ResetsAt: usageNow.Add(66 * time.Minute), ObservedAt: usageNow.Add(-40 * time.Minute)}
	m, _ := usageBoard(t, PaletteANSI16, report, 50)
	_, plain := screen(t, m)
	equal(t, plain[3], "! Claude 5h quota 91% · resets in 1h 6m · seen 40m ago")
	equal(t, plain[4], "! Codex week quota 86% · resets in 2d 5h")
	_, _ = m.Update(tea.WindowSizeMsg{Width: 40, Height: 29})
	_, plain = screen(t, m)
	equal(t, plain[3], "! Claude 5h quota 91%")
	equal(t, plain[4], "! Codex week quota 86% · resets in 2d 5h")
}

func TestQuotaWarningPalettes(t *testing.T) {
	for _, c := range []struct {
		palette       Palette
		warning, dim  []sgr
		fill, empties []sgr
	}{
		{PaletteTrueColor, []sgr{sgrBold, toneWarning.colour.fg()}, []sgr{toneDim.colour.fg()},
			[]sgr{toneWarning.colour.fg()}, []sgr{toneRule.colour.fg()}},
		{PaletteANSI16, []sgr{sgrBold, sgrYellow}, []sgr{sgrFaint}, []sgr{sgrYellow}, []sgr{sgrFaint}},
		{PaletteNoColor, []sgr{sgrBold}, []sgr{sgrFaint}, nil, []sgr{sgrFaint}},
	} {
		m, _ := usageBoard(t, c.palette, handoffUsage(86), 80)
		styled, _ := screen(t, m)
		equal(t, styled[3], paint("!", c.warning...)+" Codex week quota "+paint("86%", c.warning...)+paint(" · resets in 2d 5h", c.dim...))
		key(m, 'm', 0)
		styled, _ = screen(t, m)
		codex := styled[7]
		contains(t, codex, paint(strings.Repeat("█", 17), c.fill...)+paint(strings.Repeat("░", 3), c.empties...))
		contains(t, codex, paint("86%", c.warning...))
		contains(t, codex, paint(strings.Repeat("█", 3), nil...)+paint(strings.Repeat("░", 17), c.empties...)+strings.Repeat(" ", 3)+" 18%")
	}
}

func TestOpenMetricsShowQuotaThroughputAndTokens(t *testing.T) {
	m, _ := usageBoard(t, PaletteANSI16, handoffUsage(86), 80)
	key(m, 'm', 0)
	_, plain := screen(t, m)
	equal(t, plain[3], "to Dec 09 15:04Z   m less")
	equal(t, plain[4], "")
	quota := func(name string, cells ...string) string {
		row := fmt.Sprintf("%-16s", name)
		for i := 0; i < len(cells); i += 3 {
			row += fmt.Sprintf("%-23s%4s   %-11s", cells[i], cells[i+1], cells[i+2])
		}
		return strings.TrimRight(row, " ")
	}
	bar := func(n int) string { return strings.Repeat("█", n) + strings.Repeat("░", 20-n) }
	equal(t, plain[5], quota("Quota · account", "5h window", "used", "resets", "Week", "used", "resets"))
	equal(t, plain[6], quota("Claude", bar(10), "52%", "in 1h 6m", bar(6), "31%", "in 4d"))
	equal(t, plain[7], quota("Codex", bar(3), "18%", "in 2h 31m", bar(17), "86%", "in 2d 5h"))
	equal(t, plain[8], "")
	equal(t, strings.HasPrefix(plain[9], "Throughput · 30d"), true)
	equal(t, plain[12], "")
	grid := "%-26s%9s%9s%9s%9s%9s"
	equal(t, plain[13], fmt.Sprintf(grid, "Tokens · 30d · 58.1M total", "in", "out", "cache", "total", "share"))
	equal(t, plain[14], fmt.Sprintf(grid, "Anthropic", "3.5M", "1.5M", "36.2M", "41.2M", "71%"))
	equal(t, plain[15], fmt.Sprintf(grid, "  claude-opus-5-5", "2.1M", "900.0K", "24.8M", "27.8M", "48%"))
	equal(t, plain[16], fmt.Sprintf(grid, "  claude-sonnet-5-5", "1.4M", "600.0K", "11.4M", "13.4M", "23%"))
	// A vendor with one model has no model row.
	equal(t, plain[17], fmt.Sprintf(grid, "OpenAI", "1.8M", "700.0K", "14.4M", "16.9M", "29%"))
	equal(t, plain[18], "")
	equal(t, plain[19], heading("◆ Waiting for user 1"))

	styled, _ := screen(t, m)
	contains(t, styled[14], paint("41.2M", sgrBold))
	equal(t, strings.HasPrefix(styled[15], paint("", sgrFaint)) || strings.HasPrefix(styled[15], "\x1b[2m"), true)
}

func TestUsageTableStates(t *testing.T) {
	// Unknown windows read unknown, have no bar and never warn; a stale
	// report shows its age; an empty window has no vendor rows; skipped
	// input is counted.
	report := usage.Build(usage.Input{From: usageNow.Add(-time.Hour), To: usageNow, Now: usageNow,
		Observations: []usage.Observation{usageWindow(usage.Codex, usage.Week, 99, time.Hour, 3*time.Hour),
			usageWindow(usage.Claude, usage.FiveHour, 2, time.Hour, time.Minute)},
		Sources: usage.Stats{Malformed: 2, Oversized: 1, Skipped: 3, Truncated: true}})
	m, _ := usageBoard(t, PaletteANSI16, report, 1)
	_, plain := screen(t, m)
	equal(t, plain[3], "! Codex week quota 99% · resets in 1h · seen 3h ago")
	key(m, 'm', 0)
	_, plain = screen(t, m)
	// Any use shows at least one cell.
	equal(t, plain[6], fmt.Sprintf("%-16s%-23s%4s   %-11s%s", "Claude", "█"+strings.Repeat("░", 19), "2%", "in 1h", "unknown"))
	equal(t, strings.HasSuffix(plain[7], "99%   in 1h      seen 3h ago"), true)
	equal(t, strings.Contains(plain[7], "unknown"), true)
	equal(t, plain[14], "No task-attributed harness tokens in the window")
	equal(t, plain[15], "skipped 2 malformed, 1 oversized, 3 files; a read bound was reached")

	// Long model names are cut to the label column.
	long := usage.Build(usage.Input{From: usageNow.Add(-time.Hour), To: usageNow, Now: usageNow, Records: []usage.Record{
		usageRecord(usage.Claude, "a", strings.Repeat("m", 40), 1, 1, 1), usageRecord(usage.Claude, "b", "short", 1, 1, 1)}})
	m, _ = usageBoard(t, PaletteNoColor, long, 80)
	key(m, 'm', 0)
	_, plain = screen(t, m)
	contains(t, strings.Join(plain, "\n"), "  "+strings.Repeat("m", 22)+"…")
	equal(t, strings.Contains(strings.Join(plain, "\n"), "skipped"), false)
}

func TestUsageLoadingFollowsTheProject(t *testing.T) {
	m, calls := usageBoard(t, PaletteANSI16, handoffUsage(86), 80)
	equal(t, *calls, 1)
	// A board refresh within a minute does not read usage again.
	equal(t, m.loadUsage() == nil, true)
	m.clock = func() time.Time { return usageNow.Add(time.Minute) }
	cmd := m.loadUsage()
	equal(t, cmd != nil, true)
	equal(t, m.loadUsage() == nil, true)
	// A failed refresh keeps the last report and the next one may retry.
	m.Update(usageLoaded{owner: owner, at: usageNow.Add(time.Minute), err: errors.New("unavailable")})
	_, plain := screen(t, m)
	equal(t, plain[3], "! Codex week quota 86% · resets in 2d 5h")

	// A board load triggers the read; a reply for another project is
	// dropped and the open project is read instead.
	m.clock = func() time.Time { return usageNow.Add(3 * time.Minute) }
	_, cmd = m.Update(loaded{location: m.selection, board: throughputSnapshot()})
	equal(t, cmd != nil, true)
	other := project.ID(strings.Repeat("c", 64))
	equal(t, m.acceptUsage(usageLoaded{owner: other}) != nil, true)
	equal(t, m.usageInFlight, true)
	m.usageInFlight = false

	// Opening another project drops the previous report.
	m.open(location{owner: other})
	equal(t, m.usage == nil, true)
	m.selection = location{owner: other}
	m.acceptUsage(usageLoaded{owner: other, err: errors.New("unavailable")})
	equal(t, m.usage == nil, true)
	m.selection = location{owner: owner, phase: 5}
	m.save(loaded{location: m.selection, board: throughputSnapshot()})
	key(m, 'm', 0)
	_, plain = screen(t, m)
	equal(t, plain[5], "Quota and tokens unavailable")

	// Without a reader nothing is read and no usage rows appear.
	plainBoard := desktopBoard(t, throughputSnapshot())
	equal(t, plainBoard.loadUsage() == nil, true)
	plainBoard.selection.owner = ""
	plainBoard.usageRead = func(context.Context, project.ID, time.Time) (usage.Report, error) { return usage.Report{}, nil }
	equal(t, plainBoard.loadUsage() == nil, true)
	plainBoard.clock = nil
	equal(t, plainBoard.now().IsZero(), false)
	_ = tracking.PhaseTAD
}
