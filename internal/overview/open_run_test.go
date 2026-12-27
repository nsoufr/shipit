package overview

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/contribyard/shipit/internal/sessionhost"
	"github.com/contribyard/shipit/internal/tracking"
)

// Enter or y resumes the reviewed run, as a launch or a plain resume, and
// the box, the footer and the help say so.
func TestTask78EnterOpensTheReviewedRun(t *testing.T) {
	f, live := autopilotFixture(t)
	for _, confirm := range []rune{tea.KeyEnter, 'y'} {
		m, _ := talking(t, f, autopilotTalks(), nil, live)
		m.height, m.width = 40, 150
		if cmd := enterTalk(t, m, 1, tea.KeyEnter); cmd != nil || m.Reopen().Run != "" {
			t.Fatal("the session opened without a review")
		}
		screen := visible(m)
		contains(t, screen, "⏎ resume   esc cancel")
		if strings.Contains(screen, "confirm") {
			t.Fatalf("the review still names y alone:\n%s", screen)
		}
		if title, keys := m.helpKeys(); title != "Resume" || !slices.Contains(keys, "⏎ / y") {
			t.Fatalf("help %q %q", title, keys)
		}
		// No other key opens it.
		for _, other := range []rune{'x', 'n', ' '} {
			if cmd := key(m, other, 0); cmd != nil || m.Reopen().Run != "" {
				t.Fatalf("%q opened the session", other)
			}
		}
		if cmd := key(m, confirm, 0); cmd == nil || m.Reopen().Run != "run-ready" || m.detail().confirmation != nil {
			t.Fatalf("%q did not open the reviewed session: %+v", confirm, m.Reopen())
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
	m.ReturnFromSession(tracking.ErrRunWorkspace, reason)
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
			m.ReturnFromSession(tracking.ErrRunWorkspace, reason)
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

// Task 81 review, F1. A session of a reopened run that tmux does not list,
// and that holds the card, is shown and can be ended, but not returned to.
func TestTask81ALostRunSessionCanBeEnded(t *testing.T) {
	f, live := autopilotFixture(t)
	f.status.Lost = &tracking.DispatchSession{Session: "shipit-resume-run-ready", ProjectID: owner, TaskID: f.value.ID, Run: "run-ready",
		Harness: "codex", Kind: tracking.DispatchKindResume, Phase: "build", StartedAt: fakeNow.Add(-2 * time.Hour)}
	m, _ := talking(t, f, autopilotTalks(), nil)
	host := &fakeSessions{}
	m.SetSessions(host, "")
	m.width, m.height = 150, 40
	screen := visible(m)
	contains(t, screen, "? Codex · session lost · started 2h ago")
	contains(t, screen, "[x]  End a session")
	contains(t, screen, "x end")
	assertOnlyStyles(t, m.View().Content)
	// Neither a digit nor r attaches to it.
	key(m, '1', 0)
	key(m, 'r', 0)
	if m.Reattach().ID != "" {
		t.Fatalf("attached to a lost session: %+v", m.Reattach())
	}
	drain(m, m.loadDetail())

	key(m, 'x', 0)
	contains(t, visible(m), "End lost Codex session started 2h ago")
	contains(t, visible(m), "Session shipit-resume-run-ready · task task-1")
	contains(t, strings.Join(strings.Fields(strings.ReplaceAll(visible(m), "│", " ")), " "), "tmux does not list this session")
	host.killErr = errors.New("refused")
	drain(m, key(m, 'y', 0))
	contains(t, strings.Join(strings.Fields(visible(m)), " "), "Could not end the lost Codex session. A process may still work in the run's checkout")
	contains(t, visible(m), "session lost")
	host.killErr = nil
	key(m, 'x', 0)
	drain(m, key(m, 'y', 0))
	contains(t, visible(m), "Codex session ended")
	if screen := visible(m); strings.Contains(screen, "session lost") || strings.Contains(screen, "x end") || len(host.killed) != 2 {
		t.Fatalf("the ended session is still offered, %q:\n%s", host.killed, screen)
	}

	// Beside a running session, x asks which one. A listed one is not lost.
	m, _ = talking(t, f, autopilotTalks(), nil, live)
	m.width, m.height = 150, 40
	key(m, 'x', 0)
	contains(t, visible(m), "End Codex session started 1m ago")
	contains(t, visible(m), "End lost Codex session started 2h ago")
	key(m, tea.KeyEscape, 0)
	m.live = append(m.live, sessionhost.Session{ID: f.status.Lost.Session, Labels: live.Labels})
	if screen := visible(m); strings.Contains(screen, "session lost") {
		t.Fatalf("a listed session is lost:\n%s", screen)
	}
}
