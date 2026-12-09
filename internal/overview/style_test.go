package overview

import (
	"bytes"
	"context"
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
	// Detail views keep their own selection prefix.
	equal(t, marker(true), "> ")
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
// shipit overview until the loaded board is drawn.
func runBoardProgram(t *testing.T, output io.Writer, read func() string, env []string) string {
	t.Helper()
	snapshot := boardSnapshot()
	m := New(t.Context(), fakeReader{board: func(_ context.Context, q tracking.OverviewRequest) (tracking.OverviewSnapshot, error) {
		snapshot.OverviewRequest = q
		return snapshot, nil
	}}, owner, false)
	p := tea.NewProgram(m, tea.WithContext(t.Context()), tea.WithInput(nil), tea.WithOutput(output),
		tea.WithEnvironment(env), tea.WithWindowSize(120, 24), tea.WithoutSignalHandler())
	done := make(chan error, 1)
	go func() {
		_, err := p.Run()
		done <- err
	}()
	deadline := time.After(10 * time.Second)
	for !strings.Contains(read(), "Queue") {
		select {
		case err := <-done:
			t.Fatalf("program exited before drawing the board: %v", err)
		case <-deadline:
			p.Kill()
			t.Fatalf("board was not drawn: %q", read())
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
	// The live fixture shows green, yellow and cyan accents.
	colours := []string{"32", "33", "36"}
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

	// NO_COLOR keeps attributes and removes every colour.
	params = terminal("TERM=xterm-256color", "NO_COLOR=1")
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
