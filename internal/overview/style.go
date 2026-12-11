package overview

import (
	"fmt"
	"hash/fnv"
	"slices"
	"strings"

	"github.com/contribyard/shipit/internal/tracking"
)

// sgr is one SGR parameter, or one complete extended colour such as
// "38;2;144;80;233". Task details and the other views use only terminal
// attributes and the ANSI-16 palette. The board draws its colours through
// a Palette: a fixed truecolor theme when the terminal declares support,
// and otherwise the ANSI-16 mapping, so the terminal's own theme decides
// the actual colours. The background is never painted, apart from the
// selection band of the truecolor theme.
type sgr string

const (
	sgrBold      sgr = "1"
	sgrFaint     sgr = "2"
	sgrItalic    sgr = "3"
	sgrUnderline sgr = "4"
	sgrReverse   sgr = "7"
	sgrStrike    sgr = "9"
	sgrRed       sgr = "31"
	sgrGreen     sgr = "32"
	sgrYellow    sgr = "33"
	sgrMagenta   sgr = "35"
	sgrCyan      sgr = "36"
)

// paint wraps already-sanitized text in one SGR sequence and a full reset.
// Callers must pass text through safe or evidenceText first.
func paint(s string, codes ...sgr) string {
	if s == "" || len(codes) == 0 {
		return s
	}
	parts := make([]string, len(codes))
	for i, code := range codes {
		parts[i] = string(code)
	}
	return "\x1b[" + strings.Join(parts, ";") + "m" + s + "\x1b[m"
}

// Palette is how the board draws colour. The zero value is the ANSI-16
// mapping.
type Palette int

const (
	// PaletteANSI16 maps every role to attributes and the terminal's own
	// ANSI-16 colours.
	PaletteANSI16 Palette = iota
	// PaletteTrueColor draws the fixed 24-bit theme.
	PaletteTrueColor
	// PaletteNoColor keeps the ANSI-16 attributes and drops every colour.
	PaletteNoColor
)

// DetectPalette chooses the palette from the environment: NO_COLOR when
// set to any value, truecolor when COLORTERM declares it, else ANSI-16.
// Output that is not a terminal is made plain by the renderer.
func DetectPalette(getenv func(string) string) Palette {
	if getenv("NO_COLOR") != "" {
		return PaletteNoColor
	}
	switch strings.ToLower(getenv("COLORTERM")) {
	case "truecolor", "24bit":
		return PaletteTrueColor
	}
	return PaletteANSI16
}

// SetPalette chooses how the board draws colour.
func (m *Model) SetPalette(p Palette) { m.palette = p }

// rgb is a 24-bit colour.
type rgb struct{ r, g, b uint8 }

func (c rgb) fg() sgr { return sgr(fmt.Sprintf("38;2;%d;%d;%d", c.r, c.g, c.b)) }
func (c rgb) bg() sgr { return sgr(fmt.Sprintf("48;2;%d;%d;%d", c.r, c.g, c.b)) }

// tone is one role of the board's theme: its truecolor foreground and its
// ANSI-16 form. Text without a role keeps the terminal's own foreground.
type tone struct {
	colour   rgb
	fallback []sgr
}

func hex(r, g, b uint8) rgb { return rgb{r, g, b} }

var (
	toneDim     = tone{hex(0x8e, 0x8e, 0x98), []sgr{sgrFaint}}
	toneRule    = tone{hex(0x3d, 0x3d, 0x45), []sgr{sgrFaint}}
	toneOutline = tone{hex(0x55, 0x55, 0x5f), []sgr{sgrFaint}}
	toneActive  = tone{hex(0xe6, 0xe6, 0xea), []sgr{sgrBold}}
	// toneActiveTop is the top edge of the selected tab.
	toneActiveTop = tone{hex(0x90, 0x50, 0xe9), []sgr{sgrBold}}
	toneAccent    = tone{hex(0xb7, 0x8d, 0xef), []sgr{sgrMagenta}}
	toneWarning   = tone{hex(0xe5, 0xc0, 0x7b), []sgr{sgrYellow}}
	toneFailure   = tone{hex(0xf0, 0x78, 0x7d), []sgr{sgrRed}}
	toneSuccess   = tone{hex(0x7f, 0xd8, 0x8f), []sgr{sgrGreen}}
	// phaseTones colour the six known phases, in phases order and chosen by
	// phase ID; in ANSI-16 only Backlog is faint and the name alone says the
	// phase.
	phaseTones = []tone{
		{hex(0xa6, 0xa6, 0xb0), []sgr{sgrFaint}},
		{hex(0xf4, 0x9a, 0xc8), nil},
		{hex(0x6c, 0xb0, 0xff), nil},
		{hex(0xf2, 0xa6, 0x5a), nil},
		{hex(0x5f, 0xd3, 0xe6), nil},
		{hex(0xc3, 0xc8, 0xff), nil},
	}
	// extraPhaseTones colour flow phases other than the six known ones:
	// turquoise, clay, steel blue and peach. They avoid the purple of
	// selection and the yellow, green and red of status, read on black and
	// stay apart from the known phase tones. In ANSI-16 they carry no colour.
	extraPhaseTones = [...]tone{
		{hex(0x40, 0xd8, 0xc0), nil},
		{hex(0xc0, 0x8c, 0x78), nil},
		{hex(0x5f, 0x9c, 0xc8), nil},
		{hex(0xf2, 0xc0, 0xa8), nil},
	}
)

// phaseTone is a phase's colour by its ID: a known phase keeps its own
// tone, and any other phase gets an extra tone chosen from the FNV-1a hash
// of its name, so reordering a flow never changes its colours.
func phaseTone(phase tracking.Phase) tone {
	if i := slices.Index(phases, phase); i >= 0 {
		return phaseTones[i]
	}
	h := fnv.New32a()
	_, _ = h.Write([]byte(phase))
	return extraPhaseTones[h.Sum32()%uint32(len(extraPhaseTones))]
}

// Selection band and primary key colours of the truecolor theme.
var (
	bandFill = rgb{0x2a, 0x1a, 0x52}
	bandText = rgb{0xff, 0xff, 0xff}
	keyText  = rgb{0x00, 0x00, 0x00}
)

// isColour reports whether an SGR parameter sets a colour.
func isColour(code sgr) bool {
	return strings.HasPrefix(string(code), "3") && len(code) == 2 || strings.HasPrefix(string(code), "38;") || strings.HasPrefix(string(code), "48;")
}

// style is the SGR parameters of extra attributes and a tone.
func (m *Model) style(t tone, extra ...sgr) []sgr {
	codes := append(slices.Clone(extra), t.fallback...)
	if m.palette == PaletteTrueColor {
		codes = append(slices.Clone(extra), t.colour.fg())
	}
	if m.palette == PaletteNoColor {
		codes = slices.DeleteFunc(codes, isColour)
	}
	return codes
}

// faded is a tone's colour made faint for a stale board: faint alone in
// ANSI-16, so stale tabs read like today's faint selected tab.
func (m *Model) faded(t tone) []sgr {
	return m.style(tone{colour: t.colour}, sgrFaint)
}

// tint paints text in a tone with extra attributes.
func (m *Model) tint(s string, t tone, extra ...sgr) string {
	return paint(s, m.style(t, extra...)...)
}

// band is the selection band: a dark purple fill with white text in
// truecolor, reverse video otherwise. A stale board draws it faint.
func (m *Model) band(extra ...sgr) []sgr {
	codes := []sgr{sgrReverse}
	if m.palette == PaletteTrueColor {
		codes = []sgr{bandFill.bg(), bandText.fg()}
	}
	if m.loadErr != nil {
		codes = append(codes, sgrFaint)
	}
	return append(codes, extra...)
}

// onBand paints text on the selection band.
func (m *Model) onBand(s string, extra ...sgr) string {
	return paint(s, m.band(extra...)...)
}

// marker is the accent ▌ in the first cell of the selected row: on the
// band in truecolor, beside the reversed band otherwise.
func (m *Model) marker() string {
	codes := m.style(toneAccent)
	if m.palette == PaletteTrueColor {
		codes = append([]sgr{bandFill.bg()}, codes...)
	}
	if m.loadErr != nil {
		codes = append(codes, sgrFaint)
	}
	return paint("▌", codes...)
}

// keyBlock is the primary key: black bold text on the accent colour in
// truecolor, reversed accent in ANSI-16 and reverse bold without colour.
func (m *Model) keyBlock(key string) string {
	codes := []sgr{sgrReverse, sgrMagenta, sgrBold}
	switch m.palette {
	case PaletteTrueColor:
		codes = []sgr{toneAccent.colour.bg(), keyText.fg(), sgrBold}
	case PaletteNoColor:
		codes = []sgr{sgrReverse, sgrBold}
	}
	return paint(" "+key+" ", codes...)
}
