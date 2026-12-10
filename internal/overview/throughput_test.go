package overview

import (
	"fmt"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/contribyard/shipit/internal/tracking"
)

func figure(v float64) *float64 { return &v }

// throughputSnapshot carries the handoff's example figures for the first
// interval and only unknown samples for the second.
func throughputSnapshot() tracking.OverviewSnapshot {
	snapshot := boardSnapshot()
	snapshot.Metrics.Throughput = &tracking.ThroughputReport{Implementation: tracking.ThroughputMetrics{
		ReadyToPROpen: tracking.IntervalMetrics{Samples: 14, AvgSeconds: figure(6720), P75Seconds: figure(9060),
			P90Seconds: figure(14880), P95Seconds: figure(20640), P99Seconds: figure(33120)},
		PROpenToMerged: tracking.MergedIntervalMetrics{IntervalMetrics: tracking.IntervalMetrics{Unknown: 2}, ObservedMergeTime: 2},
	}}
	return snapshot
}

func throughputBoard(t *testing.T, p Palette) *Model {
	t.Helper()
	m := desktopBoard(t, throughputSnapshot())
	m.SetPalette(p)
	_, _ = m.Update(tea.WindowSizeMsg{Width: 120, Height: 29})
	return m
}

func TestThroughputTableOpensBelowMetricRows(t *testing.T) {
	m := throughputBoard(t, PaletteANSI16)
	// The collapsed hint names the open tables.
	_, plain := screen(t, m)
	equal(t, plain[2], "7d Delivered 3 impl · 1 parent · 0 PR   WIP 4   TAD 3/4   ! gaps   m quota, throughput, tokens")
	equal(t, strings.Contains(strings.Join(plain, "\n"), "Throughput"), false)

	key(m, 'm', 0)
	_, plain = screen(t, m)
	equal(t, plain[3], "to Dec 09 15:04Z   m less")
	equal(t, plain[4], "")
	grid := "%-26s%9s%9s%9s%9s%9s%9s"
	equal(t, plain[5], fmt.Sprintf(grid, "Throughput · 30d", "n", "avg", "p75", "p90", "p95", "p99"))
	equal(t, plain[6], fmt.Sprintf(grid, "Ready to build → PR open", "14", "1h52m", "2h31m", "4h08m", "5h44m", "9h12m"))
	equal(t, plain[7], fmt.Sprintf(grid, "PR open → merged", "0", "—", "—", "—", "—", "—")+"   +2 unknown")
	equal(t, plain[9], heading("◆ Waiting for user 1"))
}

func TestThroughputTablePalettes(t *testing.T) {
	for _, c := range []struct {
		palette Palette
		dim     []sgr
	}{
		{PaletteTrueColor, []sgr{toneDim.colour.fg()}},
		{PaletteANSI16, []sgr{sgrFaint}},
		{PaletteNoColor, []sgr{sgrFaint}},
	} {
		m := throughputBoard(t, c.palette)
		key(m, 'm', 0)
		styled, _ := screen(t, m)
		// n dim, avg bold, percentiles regular, on one right-aligned grid.
		contains(t, styled[5], "Throughput · 30d          "+strings.Repeat(" ", 8)+paint("n", c.dim...))
		contains(t, styled[6], "Ready to build → PR open  "+strings.Repeat(" ", 7)+paint("14", c.dim...)+
			strings.Repeat(" ", 4)+paint("1h52m", sgrBold)+"    2h31m    4h08m    5h44m    9h12m")
		contains(t, styled[7], paint("0", c.dim...)+strings.Repeat(" ", 8)+paint("—", sgrBold)+"        —")
		contains(t, styled[7], paint("+2 unknown", c.dim...))
	}
}

// Without throughput from the daemon, or while metrics are not ready, the
// open view keeps today's rows and states.
func TestThroughputTableAbsentStates(t *testing.T) {
	m := desktopBoard(t, boardSnapshot())
	key(m, 'm', 0)
	_, plain := screen(t, m)
	equal(t, plain[4], "")
	equal(t, plain[5], heading("◆ Waiting for user 1"))

	snapshot := throughputSnapshot()
	snapshot.Metrics = &tracking.MetricsReport{}
	m = desktopBoard(t, snapshot)
	key(m, 'm', 0)
	_, plain = screen(t, m)
	equal(t, plain[2], "Metrics catching up")
	equal(t, plain[3], "")
	snapshot.Metrics = nil
	m = desktopBoard(t, snapshot)
	key(m, 'm', 0)
	_, plain = screen(t, m)
	equal(t, plain[2], "Metrics unavailable")
}
