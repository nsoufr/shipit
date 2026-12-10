package overview

import (
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/contribyard/shipit/internal/daemon"
	"github.com/contribyard/shipit/internal/sessionhost"
	"github.com/contribyard/shipit/internal/tracking"
)

// themeColours is every truecolor the board may draw: foregrounds of the
// tones, the band text and the key block's black text.
func themeColours() []string {
	colours := []string{string(bandText.fg()), string(keyText.fg())}
	for _, t := range append([]tone{toneDim, toneRule, toneOutline, toneActive, toneActiveTop, toneAccent, toneWarning, toneFailure, toneSuccess}, phaseTones...) {
		colours = append(colours, string(t.colour.fg()))
	}
	return colours
}

// sgrUse splits every SGR sequence of a view into its extended colours,
// such as "38;2;1;2;3", and its other parameters.
func sgrUse(view string) (colours, params []string) {
	for _, match := range sgrSequence.FindAllStringSubmatch(view, -1) {
		parts := strings.Split(match[1], ";")
		for i := 0; i < len(parts); i++ {
			if (parts[i] == "38" || parts[i] == "48") && i+4 < len(parts) && parts[i+1] == "2" {
				colours = append(colours, strings.Join(parts[i:i+5], ";"))
				i += 4
				continue
			}
			if parts[i] != "" {
				params = append(params, parts[i])
			}
		}
	}
	return colours, params
}

// phaseBoard opens the Overview tab of every phase with running sessions on
// the Shaping and QA tasks.
func phaseBoard(t *testing.T, width, height int, p Palette) *Model {
	t.Helper()
	m := New(t.Context(), newPhaseReader(), owner, false)
	m.SetPalette(p)
	_, _ = m.Update(tea.WindowSizeMsg{Width: width, Height: height})
	apply(m, m.load())
	m.live = []sessionhost.Session{running("task-s1", Claude, "shipit-task-s1-claude-1", 0), running("task-a1", Codex, "shipit-task-a1-codex-1", 0)}
	return m
}

func TestDetectPaletteReadsTheEnvironment(t *testing.T) {
	for _, c := range []struct {
		env  map[string]string
		want Palette
	}{
		{nil, PaletteANSI16},
		{map[string]string{"COLORTERM": "truecolor"}, PaletteTrueColor},
		{map[string]string{"COLORTERM": "24bit"}, PaletteTrueColor},
		{map[string]string{"COLORTERM": "TrueColor"}, PaletteTrueColor},
		{map[string]string{"COLORTERM": "yes"}, PaletteANSI16},
		{map[string]string{"COLORTERM": "truecolor", "NO_COLOR": "1"}, PaletteNoColor},
		{map[string]string{"NO_COLOR": "anything"}, PaletteNoColor},
		{map[string]string{"NO_COLOR": ""}, PaletteANSI16},
	} {
		equal(t, DetectPalette(func(key string) string { return c.env[key] }), c.want)
	}
	// The zero palette of a new model is ANSI-16.
	equal(t, New(t.Context(), fakeReader{}, owner, false).palette, PaletteANSI16)
}

// Each palette draws only its own colours: truecolor only the theme, with
// the background painted solely by the selection band and the key block;
// ANSI-16 only attributes and its fallback colours; NO_COLOR attributes.
func TestBoardPaletteModes(t *testing.T) {
	for _, c := range []struct {
		palette Palette
		params  []string
	}{
		{PaletteTrueColor, []string{"1", "2"}},
		{PaletteANSI16, []string{"1", "2", "7", "31", "32", "33", "35"}},
		{PaletteNoColor, []string{"1", "2", "7"}},
	} {
		for _, stale := range []bool{false, true} {
			m := phaseBoard(t, 113, 34, c.palette)
			if stale {
				m.loadErr = daemon.ErrUnavailable
			}
			for _, open := range []bool{false, true} {
				m.metricsOpen = open
				colours, params := sgrUse(m.View().Content)
				for _, p := range params {
					if !slices.Contains(c.params, p) {
						t.Fatalf("palette %d drew SGR %s: %v", c.palette, p, params)
					}
				}
				for _, colour := range colours {
					switch {
					case c.palette != PaletteTrueColor:
						t.Fatalf("palette %d drew truecolor %s", c.palette, colour)
					case strings.HasPrefix(colour, "48;"):
						if colour != string(bandFill.bg()) && colour != string(toneAccent.colour.bg()) {
							t.Fatalf("painted background %s", colour)
						}
					case !slices.Contains(themeColours(), colour):
						t.Fatalf("colour %s is not in the theme", colour)
					}
				}
				if c.palette == PaletteTrueColor && len(colours) == 0 || c.palette != PaletteTrueColor && !slices.Contains(params, "7") {
					t.Fatalf("palette %d drew no selection: %v %v", c.palette, colours, params)
				}
			}
		}
	}
}

func TestTruecolorBoard(t *testing.T) {
	m := phaseBoard(t, 113, 34, PaletteTrueColor)
	styled, plain := screen(t, m)
	fg := func(t tone) sgr { return t.colour.fg() }
	white, fill := bandText.fg(), bandFill.bg()

	// Header: the live dot in the success colour, the rest dim.
	contains(t, styled[0], paint("●", fg(toneSuccess))+paint(" live · as of 15:04:05Z", fg(toneDim)))

	// The selected tab is outlined in the active colour under the purple top
	// edge; the others in the outline colour. Names are bold in their phase
	// colour, Overview in the terminal's own; counts and › are dim.
	if !strings.HasPrefix(styled[1], paint("╭────────────╮", fg(toneActiveTop))+"   "+paint("╭───────────╮", fg(toneOutline))+" ") {
		t.Fatalf("tab tops %q", styled[1])
	}
	edge, side := paint("│", fg(toneActive)), paint("│", fg(toneOutline))
	if !strings.HasPrefix(styled[2], edge+" "+paint("Overview", sgrBold)+" "+paint("6", fg(toneDim))+" "+edge+"   "+
		side+" "+paint("Backlog", sgrBold, fg(phaseTones[0]))+" "+paint("1", fg(toneDim))+" "+side+paint("›", fg(toneDim))+
		side+" "+paint("Shaping", sgrBold, fg(phaseTones[1]))+" ") {
		t.Fatalf("tab labels %q", styled[2])
	}
	for i, name := range phaseNames {
		contains(t, styled[2], paint(name, sgrBold, fg(phaseTones[i])))
	}
	if !strings.HasPrefix(styled[3], paint("╯            ╰", fg(toneActive))+paint("───", fg(toneActive))+paint("┴───────────┴", fg(toneActive))) {
		t.Fatalf("baseline %q", styled[3])
	}

	// The selected row: the accent ▌ on the band, then white text on the
	// band in regular weight, phase word and session mark included.
	row := "  Shape billing export" + strings.Repeat(" ", 113-4-20-26) + "● Claude  Shaping  task-s1"
	equal(t, plain[7], "▌ "+row)
	equal(t, styled[7], paint("▌", fill, fg(toneAccent))+paint(" "+row, fill, white))
	// The section holding it has its name in the accent.
	contains(t, styled[6], paint("Waiting for user", sgrBold, fg(toneAccent)))
	contains(t, styled[6], paint("◆", fg(toneWarning)))
	contains(t, styled[8], paint("✕", fg(toneFailure)))
	// Other rows: session mark in the success colour, the phase word padded
	// to seven cells in its phase colour and the dim ID.
	equal(t, styled[9], "    Verify billing totals"+strings.Repeat(" ", 113-25-25)+paint("● Codex  ", fg(toneSuccess))+
		paint("QA     ", fg(phaseTones[3]))+"  "+paint("task-a1", fg(toneDim)))
	contains(t, styled[11], paint("!", sgrBold, fg(toneWarning)))
	contains(t, styled[11], paint("Build  ", fg(phaseTones[2])))

	// The strip: dim labels, the bold ID and the phase skill on the accent
	// key block with black bold text.
	equal(t, styled[30], paint(strings.Repeat("─", 113), fg(toneRule)))
	equal(t, styled[31], paint("Task      ", fg(toneDim))+paint("task-s1", sgrBold)+paint(" · Shaping · Waiting for user · rev 2", fg(toneDim)))
	equal(t, styled[32], paint("Run       ", fg(toneDim))+paint(" s ", toneAccent.colour.bg(), keyText.fg(), sgrBold)+" "+
		paint("shipit-shape", sgrBold)+paint(" in Claude", fg(toneDim))+"   "+paint("c", sgrBold)+" "+paint("custom prompt", fg(toneDim))+
		"   "+paint("h", sgrBold)+" "+paint("switch to Codex", fg(toneDim)))
	equal(t, plain[33], "Keys      ⏎ open task   ^F search   i inbox   ? all keys   q quit")

	// A collapsed header selected sits on the band in bold.
	key(m, tea.KeySpace, 0)
	styled, _ = screen(t, m)
	head := "◆ Waiting for user 1 ▸"
	equal(t, styled[6], paint(head+" "+strings.Repeat("─", 113-ansi.StringWidth(head)-1), fill, white, sgrBold))
	key(m, tea.KeySpace, 0)

	// A stale board: the band, marker, selected tab and counts go faint.
	m.loadErr = daemon.ErrUnavailable
	styled, _ = screen(t, m)
	contains(t, styled[0], paint("✕ daemon disconnected", fg(toneFailure)))
	equal(t, styled[7], paint("▌", fill, fg(toneAccent), sgrFaint)+paint(" "+row, fill, white, sgrFaint))
	if !strings.HasPrefix(styled[1], paint("╭────────────╮", sgrFaint, fg(toneActiveTop))) ||
		!strings.HasPrefix(styled[2], paint("│", sgrFaint, fg(toneActive))+" "+paint("Overview", sgrBold)+" "+paint("6", sgrFaint, fg(toneDim))) ||
		!strings.HasPrefix(styled[3], paint("╯            ╰", sgrFaint, fg(toneActive))) {
		t.Fatalf("stale tabs %q", styled[1:4])
	}
	key(m, tea.KeySpace, 0)
	styled, _ = screen(t, m)
	equal(t, styled[6], paint(head+" "+strings.Repeat("─", 113-ansi.StringWidth(head)-1), fill, white, sgrFaint))
}

func TestANSI16AndNoColorBoard(t *testing.T) {
	row := "  Shape billing export" + strings.Repeat(" ", 113-4-20-26) + "● Claude  Shaping  task-s1"
	m := phaseBoard(t, 113, 34, PaletteANSI16)
	styled, _ := screen(t, m)
	// The ANSI-16 mapping: active outline bold, others faint, accent
	// magenta, phase names without colour but Backlog faint.
	if !strings.HasPrefix(styled[1], paint("╭────────────╮", sgrBold)+"   "+paint("╭───────────╮", sgrFaint)+" ") ||
		!strings.HasPrefix(styled[2], paint("│", sgrBold)+" "+paint("Overview", sgrBold)+" "+paint("6", sgrFaint)+" "+paint("│", sgrBold)+"   "+
			paint("│", sgrFaint)+" "+paint("Backlog", sgrBold, sgrFaint)+" "+paint("1", sgrFaint)+" "+paint("│", sgrFaint)+paint("›", sgrFaint)+
			paint("│", sgrFaint)+" "+paint("Shaping", sgrBold)+" ") {
		t.Fatalf("ANSI-16 tabs %q", styled[1:3])
	}
	equal(t, styled[7], paint("▌", sgrMagenta)+paint(" "+row, sgrReverse))
	contains(t, styled[6], paint("Waiting for user", sgrBold, sgrMagenta))
	equal(t, styled[9], "    Verify billing totals"+strings.Repeat(" ", 113-25-25)+paint("● Codex  ", sgrGreen)+"QA       "+paint("task-a1", sgrFaint))
	contains(t, styled[32], paint(" s ", sgrReverse, sgrMagenta, sgrBold))
	// A stale ANSI-16 board keeps today's faint selected tab and band.
	m.loadErr = daemon.ErrUnavailable
	styled, _ = screen(t, m)
	equal(t, styled[7], paint("▌", sgrMagenta, sgrFaint)+paint(" "+row, sgrReverse, sgrFaint))
	if !strings.HasPrefix(styled[1], paint("╭────────────╮", sgrFaint)) || !strings.HasPrefix(styled[3], paint("╯            ╰", sgrFaint)) {
		t.Fatalf("stale ANSI-16 tabs %q", styled[1:4])
	}

	// NO_COLOR keeps the attributes: bold, faint and the reversed band.
	m = phaseBoard(t, 113, 34, PaletteNoColor)
	styled, _ = screen(t, m)
	equal(t, styled[7], "▌"+paint(" "+row, sgrReverse))
	contains(t, styled[6], paint("Waiting for user", sgrBold))
	contains(t, styled[32], paint(" s ", sgrReverse, sgrBold))
	contains(t, styled[11], paint("!", sgrBold)+" Build login API")
}

// Outlined tabs need three rows, so they start at 30 terminal rows; the
// board loses only those two rows and the strip keeps its four.
func TestTabsOutlinedFromThirtyRows(t *testing.T) {
	m := phaseBoard(t, 113, 30, PaletteANSI16)
	_, plain := screen(t, m)
	equal(t, plain[1], "╭────────────╮   ╭───────────╮ ╭───────────╮ ╭─────────╮ ╭──────╮ ╭────────╮ ╭───────╮")
	equal(t, plain[2], "│ Overview 6 │   │ Backlog 1 │›│ Shaping 1 │›│ Build 1 │›│ QA 1 │›│ Ship 1 │›│ TAD 1 │")
	equal(t, plain[3], "╯            ╰───┴───────────┴─┴───────────┴─┴─────────┴─┴──────┴─┴────────┴─┴───────┴"+strings.Repeat("─", 113-86))
	equal(t, plain[4], "Metrics unavailable")
	equal(t, plain[6], "◆ Waiting for user 1 "+strings.Repeat("─", 113-21))
	equal(t, plain[26], strings.Repeat("─", 113))
	equal(t, plain[27], "Task      task-s1 · Shaping · Waiting for user · rev 2")

	_, _ = m.Update(tea.WindowSizeMsg{Width: 113, Height: 29})
	_, plain = screen(t, m)
	equal(t, plain[1], " Overview 6   Backlog 1   Shaping 1   Build 1   QA 1   Ship 1   TAD 1 ")
	equal(t, plain[2], "Metrics unavailable")
	equal(t, plain[4], "◆ Waiting for user 1 "+strings.Repeat("─", 113-21))
	equal(t, plain[25], strings.Repeat("─", 113))

	// The selected phase tab is open at the bottom; the Overview is closed.
	apply(m, key(m, tea.KeyTab, 0))
	_, _ = m.Update(tea.WindowSizeMsg{Width: 113, Height: 30})
	_, plain = screen(t, m)
	equal(t, plain[3], "┴────────────┴───╯           ╰─┴───────────┴─┴─────────┴─┴──────┴─┴────────┴─┴───────┴"+strings.Repeat("─", 113-86))
}

// Narrow terminals scroll the tabs so the selected one stays visible.
func TestTabsScrollToTheSelectedTab(t *testing.T) {
	m := phaseBoard(t, 40, 30, PaletteANSI16)
	_, plain := screen(t, m)
	equal(t, plain[2], ansi.Truncate("│ Overview 6 │   │ Backlog 1 │›│ Shaping 1 │›", 40, ""))
	apply(m, key(m, tea.KeyTab, tea.ModShift))
	equal(t, m.selection.phase, len(phases))
	_, plain = screen(t, m)
	equal(t, plain[1], "╭──────╮ ╭────────╮ ╭───────╮")
	equal(t, plain[2], "│ QA 1 │›│ Ship 1 │›│ TAD 1 │")
	equal(t, plain[3], "┴──────┴─┴────────┴─╯       ╰"+strings.Repeat("─", 11))
	// At the narrowest board the last two tabs exactly fit.
	_, _ = m.Update(tea.WindowSizeMsg{Width: 20, Height: 30})
	_, plain = screen(t, m)
	equal(t, plain[2], "│ Ship 1 │›│ TAD 1 │")
	// The one-row tabs scroll the same way.
	_, _ = m.Update(tea.WindowSizeMsg{Width: 40, Height: 29})
	_, plain = screen(t, m)
	equal(t, plain[1], " Build 1   QA 1   Ship 1   TAD 1 ")
}

// Before any data the tabs have no counts, there are no board rows and the
// strip shows only its Keys row.
func TestBoardWithoutData(t *testing.T) {
	m := New(t.Context(), newPhaseReader(), owner, false)
	_, _ = m.Update(tea.WindowSizeMsg{Width: 113, Height: 34})
	_, plain := screen(t, m)
	equal(t, plain[2], "│ Overview │   │ Backlog │›│ Shaping │›│ Build │›│ QA │›│ Ship │›│ TAD │")
	contains(t, plain[0], "Loading…")
	for _, line := range plain[6:30] {
		equal(t, line, "")
	}
	equal(t, plain[30], strings.Repeat("─", 113))
	equal(t, plain[31], "")
	equal(t, plain[32], "")
	equal(t, plain[33], "Keys      ⏎ open task   ^F search   i inbox   ? all keys   q quit")
}

// The collapsed metrics row drops TAD, then WIP, when the terminal is too
// narrow, and is cut at the edge only after that.
func TestMetricsRowNarrows(t *testing.T) {
	m := desktopBoard(t, boardSnapshot())
	for _, c := range []struct {
		width int
		want  string
	}{
		{94, "7d Delivered 3 impl · 1 parent · 0 PR   WIP 4   TAD 3/4   ! gaps   m quota, throughput, tokens"},
		{93, "7d Delivered 3 impl · 1 parent · 0 PR   WIP 4   ! gaps   m quota, throughput, tokens"},
		{84, "7d Delivered 3 impl · 1 parent · 0 PR   WIP 4   ! gaps   m quota, throughput, tokens"},
		{83, "7d Delivered 3 impl · 1 parent · 0 PR   ! gaps   m quota, throughput, tokens"},
		{40, "7d Delivered 3 impl · 1 parent · 0 PR   "},
	} {
		_, _ = m.Update(tea.WindowSizeMsg{Width: c.width, Height: 24})
		_, plain := screen(t, m)
		equal(t, plain[2], c.want)
	}
	// The stale marker counts toward the width.
	m.loadErr = daemon.ErrUnavailable
	_, _ = m.Update(tea.WindowSizeMsg{Width: 93, Height: 24})
	_, plain := screen(t, m)
	equal(t, plain[2], "7d Delivered 3 impl · 1 parent · 0 PR   WIP 4   ! gaps   stale   m quota, throughput, tokens")
}

// Wide titles are cut with … at a cell boundary; the session mark, phase
// word and ID are never cut.
func TestCardRowsKeepPhaseAndIDWithWideTitles(t *testing.T) {
	r := newPhaseReader()
	r.cards[tracking.PhaseQA][0].Title = strings.Repeat("日本語のタイトル", 20)
	for _, width := range []int{60, 61, 30} {
		m := New(t.Context(), r, owner, false)
		_, _ = m.Update(tea.WindowSizeMsg{Width: width, Height: 24})
		apply(m, m.load())
		m.live = []sessionhost.Session{running("task-a1", Codex, "shipit-task-a1-codex-1", 0)}
		_, plain := screen(t, m)
		row := plain[slicesIndex(plain, "task-a1")]
		if !strings.HasSuffix(row, "● Codex  QA       task-a1") || ansi.StringWidth(row) != width {
			t.Fatalf("row at %d cells: %q", width, row)
		}
		if width > 30 && !strings.Contains(row, "…") {
			t.Fatalf("title not cut at %d cells: %q", width, row)
		}
	}
}
