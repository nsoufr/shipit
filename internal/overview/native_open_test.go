package overview

import (
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/contribyard/shipit/internal/sessionhost"
	"github.com/contribyard/shipit/internal/tracking"
)

// Enter or y opens the reviewed native session, as a launch or a resume,
// and the box, the footer and the help say so.
func TestTask78EnterOpensTheReviewedNativeSession(t *testing.T) {
	f, live := autopilotFixture(t)
	for _, confirm := range []rune{tea.KeyEnter, 'y'} {
		m, _ := talking(t, f, autopilotTalks(), nil, live)
		m.height, m.width = 40, 150
		if cmd := enterTalk(t, m, 1, tea.KeyEnter); cmd != nil || m.Handoff().RunID != "" {
			t.Fatal("the session opened without a review")
		}
		screen := visible(m)
		contains(t, screen, "⏎ / y open   esc cancel")
		if strings.Contains(screen, "confirm") {
			t.Fatalf("the review still names y alone:\n%s", screen)
		}
		contains(t, m.detail().hints(), "⏎ / y")
		if title, keys := m.helpKeys(); title != "Open session" || !slices.Contains(keys, "⏎ / y") {
			t.Fatalf("help %q %q", title, keys)
		}
		// No other key opens it.
		for _, other := range []rune{'x', 'n', ' '} {
			if cmd := key(m, other, 0); cmd != nil || m.Handoff().RunID != "" {
				t.Fatalf("%q opened the session", other)
			}
		}
		if cmd := key(m, confirm, 0); cmd == nil || m.Handoff().RunID != "run-ready" || m.detail().confirmation != nil {
			t.Fatalf("%q did not open the reviewed session: %+v", confirm, m.Handoff())
		}
	}
}

// Every other confirmation of an action keeps y alone.
func TestTask78EnterConfirmsNoOtherAction(t *testing.T) {
	f := newInteractionFixture(t)
	m := New(t.Context(), f, owner, false)
	m.height, m.width = 40, 150
	at := detailLocation{owner: owner, task: f.value.ID, entry: "entry", panel: inboxEntry}
	apply(m, m.openDetail(at))
	d := m.detail()
	rename := renameAction(&detailState{detailLocation: detailLocation{owner: owner, task: f.value.ID}, data: detailPage{task: f.value}})
	for name, item := range map[string]intent{
		"acknowledge": {label: "Acknowledge read", at: at, read: true},
		"resolve":     {label: "Resolve", at: at, resolution: tracking.InboxResolutionInput{Disposition: tracking.InboxAcknowledged}},
		"rename":      rename,
		"end":         {label: "End session", end: sessionhost.Session{ID: "session"}},
	} {
		c := &confirmation{chosen: true, items: []intent{item}, inputs: item.fields()}
		for range c.inputs {
			c.values = append(c.values, "typed")
		}
		d.confirmation = c
		if cmd := key(m, tea.KeyEnter, 0); cmd != nil || d.confirmation != c || len(f.writes) != 0 {
			t.Fatalf("%s: Enter confirmed the action", name)
		}
		contains(t, visible(m), "y confirm   esc cancel")
		if title, keys := m.helpKeys(); title != "Review" || !slices.Contains(keys, "y") || slices.Contains(keys, "⏎ / y") {
			t.Fatalf("%s: help %q %q", name, title, keys)
		}
		if strings.Contains(d.hints(), "⏎") {
			t.Fatalf("%s: footer offers Enter: %s", name, d.hints())
		}
		d.confirmation = nil
	}
}

// A reason longer than the terminal is wide is wrapped, not cut.
func TestTask78AReturnReasonIsReadableInANarrowTerminal(t *testing.T) {
	f := newInteractionFixture(t)
	m := New(t.Context(), f, owner, false)
	m.height, m.width = 24, 60
	apply(m, m.openDetail(detailLocation{owner: owner, task: f.value.ID}))
	reason := "The prior run's owned workspace is unavailable or ambiguous. Inspect its resource journal and Git worktree registration."
	m.ReturnFromNative(tracking.ErrNativeWorkspace, reason)
	screen := visible(m)
	if got := strings.Join(strings.Fields(screen), " "); !strings.Contains(got, reason) {
		t.Fatalf("the reason is cut:\n%s", screen)
	}
	if lines := strings.Count(strings.TrimRight(screen, "\n"), "\n") + 1; lines > m.height {
		t.Fatalf("%d lines in a terminal of %d:\n%s", lines, m.height, screen)
	}
}

// However small the terminal and long the reason, the footer and the task
// stay on screen, and a review shows its box before a key can confirm it.
func TestTask78ALongReasonLeavesTheBodyAndTheFooter(t *testing.T) {
	reason := "Opening the session needs one release or another. " + strings.Repeat("The CLI the daemon found is not one of them. ", 5) + "Try again."
	for _, width := range []int{20, 40, 60, 80, 120} {
		for height := 8; height <= 30; height++ {
			f, live := autopilotFixture(t)
			m, _ := talking(t, f, autopilotTalks(), nil, live)
			m.width, m.height = width, height
			m.ReturnFromNative(tracking.ErrNativeWorkspace, reason)
			drain(m, m.resume)
			rows := strings.Split(visible(m), "\n")
			if len(rows) != height || !strings.HasPrefix(rows[height-1], "Keys ") || !strings.HasPrefix(rows[2], "Opening the session") {
				t.Fatalf("%dx%d after the refusal:\n%s", width, height, strings.Join(rows, "\n"))
			}
			if _, _, space := m.detailFrame(m.detail()); space < 1 || len(m.detailHeader(m.detail()))+space >= height {
				t.Fatalf("%dx%d leaves %d rows of the task:\n%s", width, height, space, strings.Join(rows, "\n"))
			}
			enterTalk(t, m, 1, tea.KeyEnter)
			box, _, _ := m.detail().confirmation.lines(width)
			rows = strings.Split(visible(m), "\n")
			// Breadcrumb, tabs, one row of the reason, the box and the keys.
			for i := range min(len(box), height-4) {
				if len(rows) != height || rows[3+i] != ansi.Truncate(ansi.Strip(box[i]), width, "") {
					t.Fatalf("%dx%d review:\n%s", width, height, strings.Join(rows, "\n"))
				}
			}
			if !strings.HasPrefix(rows[height-1], "? keys") {
				t.Fatalf("%dx%d review without its keys:\n%s", width, height, strings.Join(rows, "\n"))
			}
		}
	}
}
