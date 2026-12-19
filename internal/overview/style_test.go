package overview

import (
	"bytes"
	"context"
	"errors"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/contribyard/shipit/internal/tracking"
	"github.com/creack/pty"
)

func TestPaintWrapsOnlyStyledText(t *testing.T) {
	equal(t, paint("text"), "text")
	equal(t, paint("", sgrBold), "")
	equal(t, paint("text", sgrBold), "\x1b[1mtext\x1b[m")
	equal(t, paint("› ", sgrReverse, sgrBold, sgrCyan), "\x1b[7;1;36m› \x1b[m")
	equal(t, boardMarker(true), paint("› ", sgrCyan))
	equal(t, boardMarker(false), "  ")
}

// injected is provider text shaped like SGR, OSC 8 hyperlink and blink
// sequences, including a red SGR that the overview itself also uses.
const injected = "\x1b[31mevil\x1b[38;5;196mred\x1b]8;;https://example.invalid\x07link\x1b]8;;\x1b\\\x1b[5;1mblink\x1b[m"

// ownParameters are the only plain SGR parameters paint emits.
var ownParameters = []string{string(sgrBold), string(sgrFaint), string(sgrItalic), string(sgrUnderline), string(sgrReverse), string(sgrStrike),
	string(sgrRed), string(sgrGreen), string(sgrYellow), string(sgrMagenta), string(sgrCyan)}

// assertNoInjectedEscapes proves every escape in the view is an SGR made of
// the overview's own parameters and theme colours and that the injected
// text was displayed as plain text, never as one of those sequences.
func assertNoInjectedEscapes(t *testing.T, view string) {
	t.Helper()
	own := append(themeColours(), string(bandFill.bg()), string(toneAccent.colour.bg()))
	for rest := view; ; {
		at := strings.IndexByte(rest, '\x1b')
		if at < 0 {
			break
		}
		rest = rest[at:]
		match := sgrSequence.FindStringSubmatch(rest)
		if match == nil || !strings.HasPrefix(rest, match[0]) {
			t.Fatalf("non-SGR escape %q in %q", rest[:min(len(rest), 12)], view)
		}
		colours, params := sgrUse(match[0])
		for _, param := range params {
			if !slices.Contains(ownParameters, param) {
				t.Fatalf("injected SGR parameter %q in %q", match[0], view)
			}
		}
		for _, colour := range colours {
			if !slices.Contains(own, colour) {
				t.Fatalf("injected SGR colour %q in %q", match[0], view)
			}
		}
		rest = rest[len(match[0]):]
	}
	for _, forbidden := range []string{"\x1b[31mevil", "\x1b]8;", "\x1b[38;5;196m", "\x1b[5;1m"} {
		if strings.Contains(view, forbidden) {
			t.Fatalf("injected sequence %q reached the view: %q", forbidden, view)
		}
	}
	if !strings.Contains(view, "[31mevil") {
		t.Fatalf("injected text was not displayed: %q", view)
	}
}

func TestBoardNeverEmitsInjectedEscapes(t *testing.T) {
	s := boardSnapshot()
	s.Name = injected
	for i := range s.Cards {
		s.Cards[i].Title, s.Cards[i].Summary = injected, injected
	}
	for _, p := range []Palette{PaletteANSI16, PaletteTrueColor, PaletteNoColor} {
		for _, height := range []int{24, 34} {
			m := desktopBoard(t, s)
			m.SetPalette(p)
			_, _ = m.Update(tea.WindowSizeMsg{Width: 120, Height: height})
			for _, open := range []bool{false, true} {
				m.metricsOpen = open
				assertNoInjectedEscapes(t, m.View().Content)
			}
			m.loadErr = errors.New("stale")
			assertNoInjectedEscapes(t, m.View().Content)
		}
	}
	projects := New(t.Context(), fakeReader{}, "", false)
	_, _ = projects.Update(tea.WindowSizeMsg{Width: 120, Height: 24})
	projects.save(loaded{projects: tracking.Page[tracking.Project]{Items: []tracking.Project{{ID: owner, Name: injected}}}})
	assertNoInjectedEscapes(t, projects.View().Content)
}

// lockedBuffer is a concurrency-safe non-terminal program output.
type lockedBuffer struct {
	mu  sync.Mutex
	out bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.out.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.out.String()
}

var sgrSequence = regexp.MustCompile(`\x1b\[([0-9;:]*)m`)

// sgrParameters lists every SGR parameter the program actually emitted.
func sgrParameters(output string) []string {
	var params []string
	for _, match := range sgrSequence.FindAllStringSubmatch(output, -1) {
		params = append(params, strings.FieldsFunc(match[1], func(r rune) bool { return r == ';' || r == ':' })...)
	}
	return params
}

// runBoardProgram drives the real Bubble Tea program and renderer used by
// bare shipit until the loaded board is drawn, with the palette that
// environment selects.
func runBoardProgram(t *testing.T, output io.Writer, read func() string, env []string) string {
	t.Helper()
	snapshot := boardSnapshot()
	m := New(t.Context(), fakeReader{board: func(_ context.Context, q tracking.OverviewRequest) (tracking.OverviewSnapshot, error) {
		s := snapshot
		s.OverviewRequest = q
		return s, nil
	}}, owner, false)
	m.SetPalette(DetectPalette(func(key string) string {
		for _, entry := range env {
			if name, value, _ := strings.Cut(entry, "="); name == key {
				return value
			}
		}
		return ""
	}))
	m.selection.phase = 5
	return runOverviewProgram(t, m, output, read, env, "Queue")
}

func runOverviewProgram(t *testing.T, m *Model, output io.Writer, read func() string, env []string, want string) string {
	t.Helper()
	p := tea.NewProgram(m, tea.WithContext(t.Context()), tea.WithInput(nil), tea.WithOutput(output),
		tea.WithEnvironment(env), tea.WithWindowSize(120, 24), tea.WithoutSignalHandler())
	done := make(chan error, 1)
	go func() {
		_, err := p.Run()
		done <- err
	}()
	deadline := time.After(10 * time.Second)
	for !strings.Contains(read(), want) {
		select {
		case err := <-done:
			t.Fatalf("program exited before drawing %q: %v", want, err)
		case <-deadline:
			p.Kill()
			t.Fatalf("program did not draw %q: %q", want, read())
		case <-time.After(10 * time.Millisecond):
		}
	}
	p.Quit()
	if err := <-done; err != nil {
		t.Fatalf("program failed: %v", err)
	}
	return read()
}

func TestRendererDowngradesStylesForTerminalProfile(t *testing.T) {
	// The live fixture shows green, yellow and the magenta accent.
	colours := []string{"32", "33", "35"}
	terminal := func(env ...string) []string {
		t.Helper()
		master, slave, err := pty.Open()
		if err != nil {
			t.Fatal(err)
		}
		defer master.Close()
		defer slave.Close()
		if err := pty.Setsize(master, &pty.Winsize{Rows: 24, Cols: 120}); err != nil {
			t.Fatal(err)
		}
		var received lockedBuffer
		go func() { _, _ = io.Copy(&received, master) }()
		return sgrParameters(runBoardProgram(t, slave, received.String, env))
	}

	// A colour terminal receives the ANSI-16 accents and attributes.
	params := terminal("TERM=xterm-256color")
	t.Logf("colour terminal SGR parameters: %v", params)
	for _, want := range append([]string{"1", "2", "7"}, colours...) {
		if !slices.Contains(params, want) {
			t.Fatalf("colour terminal lacks SGR %s: %v", want, params)
		}
	}

	// A terminal that declares truecolor receives the theme: the selection
	// band's fill and white text and the accent marker, not magenta.
	params = terminal("TERM=xterm-256color", "COLORTERM=truecolor")
	t.Logf("truecolor terminal SGR parameters: %v", params)
	joined := " " + strings.Join(params, " ") + " "
	for _, want := range []sgr{bandFill.bg(), bandText.fg(), toneAccent.colour.fg(), toneWarning.colour.fg()} {
		if !strings.Contains(joined, " "+strings.ReplaceAll(string(want), ";", " ")+" ") {
			t.Fatalf("truecolor terminal lacks %s: %v", want, params)
		}
	}
	if slices.Contains(params, "35") {
		t.Fatalf("truecolor terminal drew the ANSI-16 selection: %v", params)
	}

	// NO_COLOR keeps attributes and removes every colour, even where the
	// terminal declares truecolor.
	params = terminal("TERM=xterm-256color", "COLORTERM=truecolor", "NO_COLOR=1")
	t.Logf("NO_COLOR SGR parameters: %v", params)
	for _, want := range []string{"1", "2", "7"} {
		if !slices.Contains(params, want) {
			t.Fatalf("NO_COLOR lost attribute %s: %v", want, params)
		}
	}
	// Any foreground or background colour, including extended forms, is
	// rejected. 39 and 49 only restore the terminal defaults.
	for _, param := range params {
		if n, err := strconv.Atoi(param); err != nil || n >= 30 && n <= 38 || n >= 40 && n <= 48 || n >= 90 && n <= 107 {
			t.Fatalf("NO_COLOR emitted colour %s: %v", param, params)
		}
	}

	// Output that is not a terminal is plain text.
	var plain lockedBuffer
	output := runBoardProgram(t, &plain, plain.String, []string{"TERM=xterm-256color"})
	if params := sgrParameters(output); len(slices.DeleteFunc(params, func(p string) bool { return p == "0" })) != 0 {
		t.Fatalf("non-terminal output kept styles: %v", params)
	}
	if !strings.Contains(output, "Queue one") {
		t.Fatalf("non-terminal output lost the board: %q", output)
	}
}

func TestRendererDrawsAgentFrameWithoutStylesOnNonTerminal(t *testing.T) {
	f := newInteractionFixture(t)
	m, _ := talking(t, f, nil, nil, running(f.value.ID, Codex, "agent-fixture", time.Minute))
	var plain lockedBuffer
	output := runOverviewProgram(t, m, &plain, plain.String, []string{"TERM=xterm-256color"}, "esc back")
	for _, want := range []string{"Agents · 1 running", "[1] ● Codex", "Skills", "custom prompt", "Actions", "Move card", "Keys"} {
		contains(t, output, want)
	}
	if params := sgrParameters(output); len(slices.DeleteFunc(params, func(p string) bool { return p == "0" })) != 0 {
		t.Fatalf("non-terminal agent view kept styles: %v", params)
	}
}
