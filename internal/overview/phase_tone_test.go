package overview

import (
	"context"
	"fmt"
	"hash/fnv"
	"math"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/contribyard/shipit/internal/flow"
	"github.com/contribyard/shipit/internal/tracking"
)

// flowBoard opens the Overview tab of a flow with the named phases, one
// queued card in each phase.
func flowBoard(t *testing.T, names []string, width, height int, p Palette) *Model {
	t.Helper()
	phasesOf := make([]flow.Phase, len(names))
	for i, name := range names {
		phasesOf[i] = flow.Phase{Name: name}
	}
	r := &flowFixtureReader{view: tracking.FlowView{ProjectID: owner, Source: "user",
		Definition: flow.Definition{Phases: phasesOf, Done: names[len(names)-1]}}}
	r.board = func(_ context.Context, q tracking.OverviewRequest) (tracking.OverviewSnapshot, error) {
		result := tracking.OverviewSnapshot{OverviewRequest: q, Name: "Flow fixture", At: boardAt,
			PhaseCounts: map[tracking.Phase]int{"overview": len(names)}}
		for i, name := range names {
			if q.Phase == "overview" || q.Phase == tracking.Phase(name) {
				result.Cards = append(result.Cards, tracking.OverviewCard{TaskID: tracking.TaskID(fmt.Sprintf("task-%02d", i)),
					Title: "Card in " + name, Phase: tracking.Phase(name), Status: tracking.StatusQueued})
				result.PhaseCounts[tracking.Phase(name)] = 1
			}
		}
		return result, nil
	}
	m := New(t.Context(), r, owner, false)
	m.SetPalette(p)
	_, _ = m.Update(tea.WindowSizeMsg{Width: width, Height: height})
	apply(m, m.load())
	return m
}

// customPhases is n distinct valid flow phase names.
func customPhases(n int) []string {
	names := make([]string, n)
	for i := range names {
		names[i] = fmt.Sprintf("stage-%02d", i+1)
	}
	return names
}

func TestOverviewManyPhaseFlowsDrawEveryTab(t *testing.T) {
	for _, n := range []int{1, 6, 7, 32} {
		for _, p := range []Palette{PaletteANSI16, PaletteTrueColor, PaletteNoColor} {
			for _, size := range [][2]int{{80, 34}, {40, 34}, {80, 24}, {40, 24}} {
				t.Run(fmt.Sprintf("%d phases palette %d %dx%d", n, p, size[0], size[1]), func(t *testing.T) {
					m := flowBoard(t, customPhases(n), size[0], size[1], p)
					for tab := 0; tab <= n; tab++ {
						styled, plain := screen(t, m)
						if len(styled) == 0 || plain[0] == "" {
							t.Fatalf("empty view on tab %d", tab)
						}
						apply(m, key(m, tea.KeyTab, 0))
					}
				})
			}
		}
	}
}

// fg is a tone's truecolor foreground.
func fg(t tone) sgr { return t.colour.fg() }

// fnvTone is the extra tone the FNV-1a hash of a name selects.
func fnvTone(name string) tone {
	h := fnv.New32a()
	_, _ = h.Write([]byte(name))
	return extraPhaseTones[h.Sum32()%uint32(len(extraPhaseTones))]
}

func TestOverviewPhaseToneIsChosenByName(t *testing.T) {
	for i, phase := range phases {
		equal(t, string(fg(phaseTone(phase))), string(fg(phaseTones[i])))
	}
	for _, name := range append(customPhases(32), "intake", "verify", "Build", "overview") {
		got := phaseTone(tracking.Phase(name))
		equal(t, string(fg(got)), string(fg(fnvTone(name))))
		equal(t, string(fg(phaseTone(tracking.Phase(name)))), string(fg(got)))
		if got.fallback != nil {
			t.Fatalf("extra tone of %s has an ANSI-16 form %v", name, got.fallback)
		}
	}
	// Every extra tone is reachable from some name.
	used := map[rgb]bool{}
	for _, name := range customPhases(32) {
		used[phaseTone(tracking.Phase(name)).colour] = true
	}
	equal(t, len(used), len(extraPhaseTones))
}

func TestOverviewReorderedFlowKeepsPhaseTones(t *testing.T) {
	for _, order := range [][]string{{"build", "shaping", "intake"}, {"intake", "shaping", "build"}} {
		m := flowBoard(t, order, 120, 34, PaletteTrueColor)
		styled, _ := screen(t, m)
		contains(t, styled[2], paint("Build", sgrBold, fg(phaseTones[2])))
		contains(t, styled[2], paint("Shaping", sgrBold, fg(phaseTones[1])))
		contains(t, styled[2], paint("intake", sgrBold, fg(fnvTone("intake"))))
	}
}

func TestOverviewCustomPhasesShareTabAndCardTones(t *testing.T) {
	names := []string{"intake", "build", "verify", "release", "observe", "learn", "archive"}
	m := flowBoard(t, names, 160, 40, PaletteTrueColor)
	styled, plain := screen(t, m)
	view := strings.Join(styled, "\n")
	for i, name := range names {
		tn := phaseTone(tracking.Phase(name))
		contains(t, styled[2], paint(phaseName(tracking.Phase(name)), sgrBold, fg(tn)))
		// The card's phase word is padded to the widest name, 7 cells, in the
		// tab's tone; the first card is selected and sits on the band.
		if i > 0 {
			contains(t, view, paint(fmt.Sprintf("%-7s", phaseName(tracking.Phase(name))), fg(tn))+"  ")
		}
	}
	if !strings.HasSuffix(plain[7], " intake   task-00") || !strings.HasPrefix(plain[7], "▌   Card in intake ") {
		t.Fatalf("selected row %q", plain[7])
	}

	for _, p := range []Palette{PaletteANSI16, PaletteNoColor} {
		m := flowBoard(t, names, 160, 40, p)
		styled, _ := screen(t, m)
		view := strings.Join(styled, "\n")
		// Unknown phases keep the terminal's foreground; Build keeps no colour
		// either, as every non-Backlog phase in ANSI-16.
		contains(t, styled[2], paint("intake", sgrBold))
		contains(t, styled[2], paint("Build", sgrBold))
		contains(t, view, "  intake   ")
		if strings.Contains(view, "38;2;") {
			t.Fatalf("palette %d drew a truecolor: %q", p, view)
		}
	}
}

func TestOverviewLongPhaseNamesTruncateBeforeTheID(t *testing.T) {
	long := "a-very-long-phase-name-for-test"
	m := flowBoard(t, []string{"qa", long}, 80, 24, PaletteTrueColor)
	styled, plain := screen(t, m)
	view := strings.Join(plain, "\n")
	// The phase column is capped at phaseWordCap cells; longer names end in
	// an ellipsis and shorter ones are padded to the cap.
	contains(t, view, "QA            task-00")
	contains(t, view, "a-very-long…  task-01")
	contains(t, strings.Join(styled, "\n"), paint("a-very-long…", fg(fnvTone(long))))
	// The full name stays in the tab.
	contains(t, view, long)

	for _, width := range []int{40, 20} {
		m := flowBoard(t, []string{"qa", long}, width, 24, PaletteANSI16)
		_, plain := screen(t, m)
		found := 0
		for _, line := range plain {
			if strings.HasSuffix(line, "QA            task-00") || strings.HasSuffix(line, "a-very-long…  task-01") {
				found++
				if ansi.StringWidth(line) > width {
					t.Fatalf("row wider than %d: %q", width, line)
				}
			}
		}
		if width == 40 {
			equal(t, found, 2)
			// The title gives way first.
			contains(t, strings.Join(plain, "\n"), "Card in a-v…   a-very-long…  task-01")
		}
	}
}

func TestOverviewManyTabsScrollToTheSelection(t *testing.T) {
	names := customPhases(32)
	for _, width := range []int{80, 40} {
		for _, height := range []int{34, 24} {
			m := flowBoard(t, names, width, height, PaletteTrueColor)
			for tab := 1; tab <= len(names); tab++ {
				apply(m, key(m, tea.KeyTab, 0))
				_, plain := screen(t, m)
				contains(t, strings.Join(plain[:4], "\n"), names[tab-1])
			}
		}
	}
}

// lab is a colour in CIE L*a*b* (D65), for perceptual distances.
func lab(c rgb) [3]float64 {
	lin := func(v uint8) float64 {
		f := float64(v) / 255
		if f <= 0.04045 {
			return f / 12.92
		}
		return math.Pow((f+0.055)/1.055, 2.4)
	}
	r, g, b := lin(c.r), lin(c.g), lin(c.b)
	x := (0.4124*r + 0.3576*g + 0.1805*b) / 0.95047
	y := 0.2126*r + 0.7152*g + 0.0722*b
	z := (0.0193*r + 0.1192*g + 0.9505*b) / 1.08883
	f := func(t float64) float64 {
		if t > 0.008856 {
			return math.Cbrt(t)
		}
		return 7.787*t + 16.0/116
	}
	return [3]float64{116*f(y) - 16, 500 * (f(x) - f(y)), 200 * (f(y) - f(z))}
}

func deltaE(a, b rgb) float64 {
	p, q := lab(a), lab(b)
	return math.Sqrt((p[0]-q[0])*(p[0]-q[0]) + (p[1]-q[1])*(p[1]-q[1]) + (p[2]-q[2])*(p[2]-q[2]))
}

func TestOverviewExtraPhaseTonesFollowTheHandoff(t *testing.T) {
	// Reserved: purple selection and focus, status yellow, green and red,
	// text, and the six known phase tones.
	reserved := []rgb{toneAccent.colour, toneActiveTop.colour, bandFill, toneWarning.colour, toneFailure.colour,
		toneSuccess.colour, toneActive.colour, toneDim.colour, bandText}
	for _, known := range phaseTones {
		reserved = append(reserved, known.colour)
	}
	luminance := func(c rgb) float64 {
		l := lab(c)[0]
		return math.Pow((l+16)/116, 3)
	}
	for i, extra := range extraPhaseTones {
		if extra.fallback != nil {
			t.Fatalf("extra tone %d has an ANSI-16 colour", i)
		}
		// WCAG contrast on black.
		if ratio := (luminance(extra.colour) + 0.05) / 0.05; ratio < 7 {
			t.Fatalf("extra tone %d contrast %.1f on black", i, ratio)
		}
		for _, other := range reserved {
			if d := deltaE(extra.colour, other); d < 18 {
				t.Fatalf("extra tone %d is %.1f from reserved %v", i, d, other)
			}
		}
		for j, other := range extraPhaseTones {
			if d := deltaE(extra.colour, other.colour); j != i && d < 15 {
				t.Fatalf("extra tones %d and %d are %.1f apart", i, j, d)
			}
		}
	}
}
