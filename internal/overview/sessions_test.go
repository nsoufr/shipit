package overview

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/contribyard/shipit/internal/sessionhost"
	"github.com/contribyard/shipit/internal/tracking"
)

// fakeSessions is a session host that lists what it holds and records ends.
type fakeSessions struct {
	items   []sessionhost.Session
	listErr error
	killErr error
	killed  []string
}

func (f *fakeSessions) List(context.Context) ([]sessionhost.Session, error) {
	return f.items, f.listErr
}

func (f *fakeSessions) Kill(_ context.Context, id string) error {
	f.killed = append(f.killed, id)
	return f.killErr
}

func running(task tracking.TaskID, harness Harness, id string, age time.Duration) sessionhost.Session {
	return sessionhost.Session{ID: id, Started: fakeNow.Add(-age),
		Labels: sessionhost.Labels{Project: string(owner), Task: string(task), Harness: string(harness), Kind: "custom"}}
}

func quits(t *testing.T, cmd tea.Cmd) {
	t.Helper()
	if cmd == nil {
		t.Fatal("no command")
	}
	if _, ok := cmd().(tea.QuitMsg); !ok {
		t.Fatal("the overview did not quit to show the session")
	}
}

// withSessions opens the task with a host holding sessions, listed as on
// the refresh cadence.
func withSessions(t *testing.T, f *interactionFixture, items ...sessionhost.Session) (*Model, *fakeSessions) {
	t.Helper()
	m := openFixture(t, f, detailLocation{owner: owner, task: f.value.ID})
	host := &fakeSessions{items: items}
	m.SetSessions(host, "")
	m.Update(m.listSessions()())
	return m, host
}

// drain applies every message of a command without timers.
func drain(m *Model, cmd tea.Cmd) {
	msg := cmd()
	if batch, ok := msg.(tea.BatchMsg); ok {
		for _, next := range batch {
			if next != nil {
				drain(m, next)
			}
		}
		return
	}
	m.Update(msg)
}

func TestDispatchPanelOffersToReturnToARunningSession(t *testing.T) {
	f := newInteractionFixture(t)
	other := running("another-task", Codex, "shipit-another-codex-1", time.Minute)
	m, _ := withSessions(t, f, running(f.value.ID, Claude, "shipit-task-1-claude-1", 12*time.Minute), other)
	contains(t, visible(m), "Agents · 1 running")
	contains(t, visible(m), "[1] ● Claude · phase unknown")
	contains(t, visible(m), "[x]  End a session")
	contains(t, detailScreen(m)[23], "1 session  x end  r return")
	assertOnlyStyles(t, m.View().Content)
	m.live = append([]sessionhost.Session{running(f.value.ID, Codex, "shipit-task-1-codex-1", 0)}, m.live...)
	contains(t, visible(m), "Agents · 2 running")
	contains(t, visible(m), "[1] ● Codex · phase unknown")
	contains(t, visible(m), "[2] ● Claude · phase unknown")
	_, _ = m.Update(tea.WindowSizeMsg{Width: 120, Height: 12})
	contains(t, visible(m), "[1] ● Codex · phase unknown")
	contains(t, visible(m), "[2] ● Claude · phase unknown")
	contains(t, visible(m), "1 2 session  x end  r return")
	// A listing that fails keeps the last sessions.
	m.Update(sessionsListed{err: errors.New("tmux failed")})
	equal(t, len(m.taskSessions(owner, f.value.ID)), 2)
	// Other tabs of the task keep them; the inbox has none.
	if len(m.sessionTarget(&detailState{detailLocation: detailLocation{owner: owner, panel: inbox}})) != 0 {
		t.Fatal("the inbox offered task sessions")
	}
}

func TestReturnToTheOnlyOrAChosenSession(t *testing.T) {
	f := newInteractionFixture(t)
	only := running(f.value.ID, Claude, "shipit-task-1-claude-1", 12*time.Minute)
	m, _ := withSessions(t, f, only)
	quits(t, key(m, 'r', 0))
	if m.Reattach() != only {
		t.Fatalf("reattach %+v", m.Reattach())
	}
	m.ReturnFromSession(nil, "")
	if m.Reattach().ID != "" || m.detail().output != "Claude session ended" {
		t.Fatalf("after the session ended: %+v %q", m.Reattach(), m.detail().output)
	}
	// With several, r lists them newest first to choose from.
	newer := running(f.value.ID, Codex, "shipit-task-1-codex-1", time.Hour+time.Minute)
	m, _ = withSessions(t, f, running(f.value.ID, Codex, "shipit-task-1-codex-2", 0), newer)
	if cmd := key(m, 'r', 0); cmd != nil {
		t.Fatal("r with several sessions did not ask which")
	}
	contains(t, visible(m), "Running sessions")
	contains(t, visible(m), "Return to Codex session started just now")
	contains(t, visible(m), "Return to Codex session started 1h ago")
	key(m, tea.KeyDown, 0)
	quits(t, key(m, tea.KeyEnter, 0))
	if m.Reattach() != newer || m.detail().confirmation != nil {
		t.Fatalf("chose %+v", m.Reattach())
	}
}

func TestDetachedSessionOffersEnterToReturn(t *testing.T) {
	f := newInteractionFixture(t)
	s := running(f.value.ID, Claude, "shipit-task-1-claude-1", 0)
	m, host := withSessions(t, f)
	// The host lists the session by the time the task reloads.
	host.items = []sessionhost.Session{s}
	m.dispatch = Dispatch{TaskID: f.value.ID, Harness: Claude}
	m.ReturnDetached(s)
	drain(m, m.resume)
	fixedClock(m)
	contains(t, visible(m), "Claude is still running · ⏎ or r to return")
	contains(t, visible(m), "1 session  x end  r return")
	quits(t, key(m, tea.KeyEnter, 0))
	equal(t, m.Reattach().ID, s.ID)
	// Any other key ends the offer: Enter then folds the Summary.
	m.ReturnDetached(s)
	m.ReturnDetached(s)
	equal(t, len(m.live), 1)
	drain(m, m.resume)
	key(m, tea.KeyDown, 0)
	if cmd := key(m, tea.KeyEnter, 0); cmd != nil {
		t.Fatal("Enter returned after another key")
	}
}

func TestEndingASessionAsksFirst(t *testing.T) {
	f := newInteractionFixture(t)
	s := running(f.value.ID, Claude, "shipit-task-1-claude-1", 12*time.Minute)
	m, host := withSessions(t, f, s)
	key(m, 'x', 0)
	contains(t, visible(m), "End Claude session started 12m ago")
	// The subject wraps at spaces: the timestamp is one token.
	contains(t, visible(m), "Session shipit-task-1-claude-1 · task task-1 ·")
	contains(t, visible(m), "│          started 2026-12-09T08:48:00Z")
	contains(t, visible(m), "Ends the session and its harness.")
	cmd := key(m, 'y', 0)
	contains(t, visible(m), "Ending the Claude session…")
	host.items = nil
	apply(m, apply(m, cmd))
	equal(t, strings.Join(host.killed, ","), s.ID)
	contains(t, visible(m), "Claude session ended")
	if len(m.live) != 0 {
		t.Fatalf("ended session still shown: %+v", m.live)
	}
	for _, tc := range []struct {
		err  error
		want string
		left int
	}{
		{sessionhost.ErrNotFound, "Claude session had already ended", 0},
		{errors.New("tmux failed"), "Could not end the Claude session. Return to it with r and exit the harness.", 1},
	} {
		m, host = withSessions(t, f, s)
		host.killErr = tc.err
		key(m, 'x', 0)
		m.Update(key(m, 'y', 0)())
		contains(t, visible(m), tc.want)
		equal(t, len(m.live), tc.left)
	}
	// With several, x chooses which to end first; a result for a view that
	// moved on only refreshes the list.
	m, host = withSessions(t, f, running(f.value.ID, Claude, "shipit-task-1-claude-2", 0), s)
	key(m, 'x', 0)
	contains(t, visible(m), "Running sessions")
	key(m, tea.KeyDown, 0)
	key(m, tea.KeyEnter, 0)
	cmd = key(m, 'y', 0)
	m.generation++
	if next := apply(m, cmd); next == nil {
		t.Fatal("a stale end did not refresh the list")
	}
	equal(t, strings.Join(host.killed, ","), s.ID)
}

func TestBoardMarksTasksWithRunningSessions(t *testing.T) {
	f := newInteractionFixture(t)
	m := dispatchBoard(t, f, 1, nil)
	if strings.Contains(visible(m), "● Claude") {
		t.Fatal("marked a task without sessions")
	}
	m.live = []sessionhost.Session{running(f.value.ID, Claude, "shipit-task-1-claude-1", 0)}
	_, plain := screen(t, m)
	row := plain[slicesIndex(plain, f.value.Title)]
	if !strings.HasSuffix(row, "  ● Claude  task-1") || ansi.StringWidth(row) != 120 {
		t.Fatalf("selected row %q", row)
	}
	m.live = append(m.live, running(f.value.ID, Codex, "shipit-task-1-codex-1", time.Minute))
	m.choose(boardCard{})
	styled, plain := screen(t, m)
	row = plain[slicesIndex(plain, f.value.Title)]
	if !strings.HasSuffix(row, "● Claude ×2  task-1") {
		t.Fatalf("row %q", row)
	}
	contains(t, strings.Join(styled, "\n"), paint("● Claude ×2  ", sgrGreen))
	// Sessions of another project mark nothing.
	m.live = []sessionhost.Session{{ID: "x", Labels: sessionhost.Labels{Project: string(another), Task: string(f.value.ID)}}}
	if strings.Contains(visible(m), "● Claude") {
		t.Fatal("marked another project's session")
	}
}

func slicesIndex(rows []string, part string) int {
	for i, row := range rows {
		if strings.Contains(row, part) {
			return i
		}
	}
	return -1
}

// Without a background host, the panel says why and dispatch returns on
// exit; with one, the review says the session keeps running.
func TestBackgroundSessionsNeedAHost(t *testing.T) {
	f := newInteractionFixture(t)
	m := openFixture(t, f, detailLocation{owner: owner, task: f.value.ID})
	m.SetSessions(nil, "Background sessions need tmux; dispatch runs in the foreground.")
	contains(t, visible(m), "Background sessions need tmux; dispatch")
	contains(t, visible(m), "runs in the foreground.")
	if m.listSessions() != nil {
		t.Fatal("listed without a host")
	}
	key(m, 'c', 0)
	contains(t, visible(m), "and returns on exit.")
	contains(t, visible(m), "Shipit records nothing and starts no background run.")
	m, _ = withSessions(t, f)
	key(m, 'c', 0)
	contains(t, visible(m), "in a background session. Shift+← returns")
	contains(t, visible(m), "here and leaves it running.")
	contains(t, visible(m), "The daemon records the session and starts no")
	contains(t, visible(m), "daemon run.")
	if strings.Contains(visible(m), "records nothing") {
		t.Fatal("a background dispatch says it records nothing")
	}
	// Without sessions, r reloads.
	key(m, tea.KeyEscape, 0)
	if cmd := key(m, 'r', 0); cmd == nil {
		t.Fatal("r did not reload")
	} else if _, ok := cmd().(detailLoaded); !ok {
		t.Fatal("r did not reload")
	}
	key(m, 'x', 0)
	if m.detail().confirmation != nil {
		t.Fatal("x without sessions opened a review")
	}
	m.help = true
	contains(t, visible(m), "Return or reload")
}

func TestSessionAges(t *testing.T) {
	for at, want := range map[time.Duration]string{0: "just now", 59 * time.Second: "just now", 12 * time.Minute: "12m ago",
		3 * time.Hour: "3h ago", 50 * time.Hour: "2d ago"} {
		equal(t, age(fakeNow, fakeNow.Add(-at)), want)
	}
}

func TestTaskSummaryShowsExactDispatchTokens(t *testing.T) {
	f := newInteractionFixture(t)
	first := running(f.value.ID, Claude, "shipit-one", time.Minute)
	second := running(f.value.ID, Claude, "shipit-two", time.Minute)
	first.Labels.DispatchToken = "22222222-2222-4222-8222-000000000001"
	second.Labels.DispatchToken = "22222222-2222-4222-8222-000000000002"
	m, _ := withSessions(t, f, first, second)
	for _, s := range []sessionhost.Session{first, second} {
		contains(t, visible(m), s.ID+" · "+s.Labels.DispatchToken)
	}
}
