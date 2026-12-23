package overview

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/contribyard/shipit/internal/conversations"
	"github.com/contribyard/shipit/internal/sessionhost"
	"github.com/contribyard/shipit/internal/tracking"
)

// leftLines are the screen's lines left of the sidebar with their leading
// columns kept.
func leftLines(screen string) []string {
	var lines []string
	for line := range strings.SplitSeq(screen, "\n") {
		left, _, _ := strings.Cut(line, "│")
		lines = append(lines, strings.TrimRight(left, " "))
	}
	return lines
}

func hasRows(t *testing.T, m *Model, wants ...string) {
	t.Helper()
	lines := leftLines(visible(m))
	for _, want := range wants {
		if !slices.Contains(lines, want) {
			t.Fatalf("no row %q in:\n%s", want, strings.Join(lines, "\n"))
		}
	}
}

func lacksText(t *testing.T, m *Model, parts ...string) {
	t.Helper()
	left := strings.Join(leftLines(visible(m)), "\n")
	for _, part := range parts {
		if strings.Contains(left, part) {
			t.Fatalf("%q is shown in:\n%s", part, left)
		}
	}
}

// openTalks opens the Conversations tab of the task on a tall screen.
func openTalks(t *testing.T, f *interactionFixture, items []conversations.Conversation, err error, sessions ...sessionhost.Session) *Model {
	t.Helper()
	m, _ := talking(t, f, items, err, sessions...)
	m.height = 60
	drain(m, m.showTab(m.detail(), talks))
	return m
}

func down(m *Model, times int) {
	for range times {
		key(m, tea.KeyDown, 0)
	}
}

func TestTask74DesignHeadingCountsTheListedConversations(t *testing.T) {
	f, live := autopilotFixture(t)
	m := openTalks(t, f, autopilotTalks(), nil, live)
	hasRows(t, m, "Conversations · 5")
	contains(t, m.View().Content, paint("Conversations", sgrBold)+paint(" · 5", sgrFaint))
	lacksText(t, m, "in this project's worktrees")

	m = openTalks(t, f, nil, nil)
	hasRows(t, m, "Conversations · 0", "No Claude or Codex conversation names this task.")

	// Loading, partial, failed and unavailable lists are not counted.
	m.detail().talks = nil
	hasRows(t, m, "Conversations", "Looking for conversations…")
	for _, err := range []error{conversations.ErrPartial, errors.New("unreadable")} {
		m = openTalks(t, f, autopilotTalks()[4:], err)
		hasRows(t, m, "Conversations")
		lacksText(t, m, "Conversations ·")
	}
	m = openFixture(t, f, detailLocation{owner: owner, task: f.value.ID, panel: talks})
	hasRows(t, m, "Conversations", "Conversation discovery is unavailable here.")
	lacksText(t, m, "Conversations ·")
}

func TestTask74DesignRowsMarkOriginStateAndRun(t *testing.T) {
	f, live := autopilotFixture(t)
	m := openTalks(t, f, autopilotTalks(), nil, live)
	hasRows(t, m,
		"› ● Codex · autopilot · 1m ago · live",
		"    “Live autopilot title”",
		"    run run-live · live-talk",
		"  ◇ Codex · autopilot · 5m ago · ready",
		"    run run-ready · ready-talk",
		"  ◇ Claude · autopilot · 7m ago · no continuation",
		"    run run-batch · batch-talk",
		"  ◇ Claude · autopilot · 2h ago · released",
		"    “Released autopilot title”",
		"    cannot be resumed · workspace released",
		// A dispatched conversation keeps the glyph's two columns empty.
		"    Codex · 2d ago",
		"    /work/linked · "+codexTalk,
	)
	lacksText(t, m, "run run-gone", "checkout-run", "autopilot · workspace released")
	styled := m.View().Content
	for _, want := range []string{
		paint("●", sgrGreen) + " Codex · autopilot · 1m ago · " + paint("live", sgrGreen),
		paint("◇", sgrFaint) + " Codex · autopilot · 5m ago · " + paint("ready", sgrCyan),
		paint("◇", sgrFaint) + " Claude · autopilot · 7m ago" + paint(" · no continuation", sgrFaint),
		paint("◇", sgrFaint) + " Claude · autopilot · 2h ago" + paint(" · released", sgrFaint),
		paint("run run-ready · ready-talk", sgrFaint),
		paint("cannot be resumed · workspace released", sgrFaint),
		paint("/work/linked · "+codexTalk, sgrFaint),
	} {
		contains(t, styled, want)
	}
	assertOnlyStyles(t, styled)

	// The run is named by its first twelve characters; the text of a
	// transcript is displayed sanitized.
	long := []conversations.Conversation{
		{Harness: "codex", ID: "0199c1a7-\x1b[31mid", Run: "run_b1da5536c0ffee00b1da5536c0ffee00", Phase: "build", Updated: fakeNow.Add(-time.Minute)},
		{Harness: "claude", ID: claudeTalk, Dir: "/work/repo", Updated: fakeNow.Add(-12 * time.Minute)},
	}
	dispatched := running(f.value.ID, Claude, "shipit-task-1-claude-1", 12*time.Minute)
	dispatched.Labels.Conversation = claudeTalk
	m = openTalks(t, f, long, nil, dispatched)
	hasRows(t, m,
		"› ◇ Codex · autopilot · 1m ago · no continuation",
		"    run run_b1da5536 · 0199c1a7- [31mid",
		// A live dispatched conversation is unchanged.
		"  ● Claude · 12m ago · live",
		"    /work/repo · "+claudeTalk,
	)
	assertOnlyStyles(t, m.View().Content)
}

func TestTask74DesignARunWithAListedConversationIsNotRepeatedBelow(t *testing.T) {
	f, live := autopilotFixture(t)
	m := openTalks(t, f, autopilotTalks(), nil, live)
	// Every run of the task has its conversation above, so the daemon
	// section has nothing to show and is left out with its heading.
	lacksText(t, m, "Daemon-recorded native runs", "Native · run", "Released · run", "live · run", "running · run",
		"No verified continuation with a ready workspace")
	equal(t, m.detail().itemCount(), 5)

	// Held ownership keeps the section for its line.
	f.status.Last = &tracking.NativeSession{AttemptID: "attempt", State: tracking.NativeLaunchIntended}
	m = openTalks(t, f, autopilotTalks(), nil, live)
	hasRows(t, m, "Daemon-recorded native runs", "Native ownership is held. Inspect shipit session status.")
	lacksText(t, m, "Native · run", "Released · run", "live · run", "running · run")
	equal(t, m.detail().itemCount(), 5)
	f.status.Last = nil

	// Runs without a listed conversation stay, and only those.
	other := running(f.value.ID, Claude, "shipit-daemon-other", 2*time.Minute)
	other.Labels.Run = "run-live-other"
	f.status.Candidates = append(f.status.Candidates, "run-other")
	f.status.Released = append(f.status.Released, "run-gone-other")
	f.status.History = append(f.status.History, "run-old")
	f.status.CandidateDetails["run-old"] = tracking.NativeCandidateDetails{Adapter: "claude", State: tracking.DaemonRunUnavailable}
	m = openTalks(t, f, autopilotTalks(), nil, live, other)
	hasRows(t, m,
		"Daemon-recorded native runs",
		"  Claude · live · run run-live-other",
		"  Native · run run-other",
		"Released · run run-gone-other · workspace released",
		"Claude · continuation unavailable · run run-old",
	)
	lacksText(t, m, "run run-live\n", "Native · run run-ready", "Released · run run-gone ", "run run-batch\n",
		"No verified continuation with a ready workspace")
	equal(t, m.detail().itemCount(), 7)
	// The rows that remain keep their attach and their native review.
	down(m, 5)
	equal(t, m.detail().selectedID(), "live/shipit-daemon-other")
	quits(t, key(m, tea.KeyEnter, 0))
	if m.Reattach() != other {
		t.Fatalf("reattach %+v", m.Reattach())
	}
	m = openTalks(t, f, autopilotTalks(), nil, live, other)
	down(m, 6)
	equal(t, m.detail().selectedID(), "native/run-other")
	for _, press := range []rune{tea.KeyEnter, 'a'} {
		key(m, press, 0)
		c := m.detail().confirmation
		if c == nil || len(c.items) != 1 || c.items[0].session.RunID != "run-other" {
			t.Fatalf("%q on the remaining native run offered %+v", press, c)
		}
		key(m, tea.KeyEsc, 0)
	}
	key(m, tea.KeyEnter, 0)
	_ = key(m, 'y', 0)
	if got := m.Handoff(); got.RunID != "run-other" || got.TaskID != f.value.ID {
		t.Fatalf("native handoff %+v", got)
	}

	// Only released and history runs remain: nothing says there is no
	// verified continuation while a ready conversation is listed above.
	f.status.Candidates = f.status.Candidates[:1]
	m = openTalks(t, f, autopilotTalks(), nil, live)
	hasRows(t, m, "Daemon-recorded native runs", "Released · run run-gone-other · workspace released")
	lacksText(t, m, "No verified continuation with a ready workspace")
	equal(t, m.detail().itemCount(), 5)
}

func TestTask74DesignAnIncompleteListKeepsEveryRunBelow(t *testing.T) {
	for _, err := range []error{conversations.ErrPartial, errors.New("unreadable")} {
		f, live := autopilotFixture(t)
		m := openTalks(t, f, autopilotTalks(), err, live)
		hasRows(t, m,
			"Daemon-recorded native runs",
			"  Codex · live · run run-live",
			"  Native · run run-ready",
			"Released · run run-gone · workspace released",
			"Claude · running · run run-batch",
		)
		equal(t, m.detail().itemCount(), 7)
	}
	// Not loaded yet.
	f, live := autopilotFixture(t)
	m := openTalks(t, f, autopilotTalks(), nil, live)
	m.detail().talks = nil
	hasRows(t, m, "› Codex · live · run run-live", "  Native · run run-ready", "Released · run run-gone · workspace released")
	equal(t, m.detail().itemCount(), 2)

	// A task without runs keeps the section as before.
	g := newInteractionFixture(t)
	m = openTalks(t, g, taskTalks(), nil)
	hasRows(t, m, "Daemon-recorded native runs", "No verified continuation with a ready workspace")
}

func TestTask74DesignTheSelectionFollowsARunToItsConversation(t *testing.T) {
	arrive := func(m *Model, f *interactionFixture, items []conversations.Conversation) {
		m.Update(conversationsListed{owner: owner, task: f.value.ID, items: items})
	}
	// The cursor is on a run's row when the list that holds the run's
	// conversation arrives: the conversation is selected.
	f, live := autopilotFixture(t)
	m := openTalks(t, f, autopilotTalks(), nil, live)
	m.detail().talks = nil
	down(m, 1)
	equal(t, m.detail().selectedID(), "native/run-ready")
	arrive(m, f, autopilotTalks())
	equal(t, m.detail().selectedID(), "conversation/codex/ready-talk")
	key(m, tea.KeyEnter, 0)
	if c := m.detail().confirmation; c == nil || len(c.items) != 1 || c.items[0].session.RunID != "run-ready" {
		t.Fatalf("native review after the list arrived: %+v", c)
	}

	m = openTalks(t, f, autopilotTalks(), nil, live)
	m.detail().talks = nil
	equal(t, m.detail().selectedID(), "live/shipit-daemon")
	arrive(m, f, autopilotTalks())
	equal(t, m.detail().selectedID(), "conversation/codex/live-talk")
	quits(t, key(m, tea.KeyEnter, 0))
	if m.Reattach() != live {
		t.Fatalf("reattach %+v", m.Reattach())
	}

	// A run without a conversation keeps the cursor while rows above it
	// come and go.
	f.status.Candidates = append(f.status.Candidates, "run-other")
	m = openTalks(t, f, autopilotTalks(), nil, live)
	m.detail().talks = nil
	down(m, 2)
	equal(t, m.detail().selectedID(), "native/run-other")
	arrive(m, f, autopilotTalks())
	equal(t, m.detail().selectedID(), "native/run-other")
	equal(t, m.detail().index, 5)
	hasRows(t, m, "› Native · run run-other")
	lacksText(t, m, "Native · run run-ready")
	without := slices.Delete(autopilotTalks(), 1, 2)
	arrive(m, f, without)
	equal(t, m.detail().selectedID(), "native/run-other")
	hasRows(t, m, "  Native · run run-ready", "› Native · run run-other")
	equal(t, m.detail().itemCount(), 6)
	key(m, tea.KeyEnter, 0)
	if c := m.detail().confirmation; c == nil || len(c.items) != 1 || c.items[0].session.RunID != "run-other" {
		t.Fatalf("native review after the list changed: %+v", c)
	}
	key(m, tea.KeyEsc, 0)
	// A list that became partial lists the runs again and keeps the cursor.
	m.Update(conversationsListed{owner: owner, task: f.value.ID, items: autopilotTalks(), err: conversations.ErrPartial})
	equal(t, m.detail().selectedID(), "native/run-other")
	hasRows(t, m, "  Codex · live · run run-live", "  Native · run run-ready", "› Native · run run-other")

	// A session listing refresh keeps a remaining run selected too.
	m.Update(sessionsListed{items: []sessionhost.Session{live}})
	equal(t, m.detail().selectedID(), "native/run-other")
}

func TestTask74DesignAReleasedConversationOpensNothing(t *testing.T) {
	f, live := autopilotFixture(t)
	for _, press := range []rune{tea.KeyEnter, 'r', 'a'} {
		m := openTalks(t, f, autopilotTalks(), nil, live)
		down(m, 3)
		equal(t, m.detail().selectedID(), "conversation/claude/gone-talk")
		before := visible(m)
		if cmd := key(m, press, 0); cmd != nil {
			t.Fatalf("%q on a released conversation ran a command", press)
		}
		if c := m.detail().confirmation; c != nil {
			t.Fatalf("%q on a released conversation opened %+v", press, c)
		}
		equal(t, visible(m), before)
		equal(t, m.detail().selectedID(), "conversation/claude/gone-talk")
		for _, next := range []rune{tea.KeyEnter, 'y'} {
			if key(m, next, 0) != nil || m.Reopen().TaskID != "" || m.Handoff().TaskID != "" || m.Reattach().ID != "" {
				t.Fatal("a released autopilot conversation resumed")
			}
		}
		lacksText(t, m, "was released, so", "A verified run and available native ownership are required.")
	}
	// a still opens the actions of every other row.
	m := openTalks(t, f, autopilotTalks(), nil, live)
	down(m, 2)
	key(m, 'a', 0)
	if c := m.detail().confirmation; c == nil || len(c.items) != 0 || c.output != "A verified run and available native ownership are required." {
		t.Fatalf("a on a conversation without a continuation: %+v", c)
	}
}

func TestTask74DesignKeysRowNamesAttachOpenRunAndResume(t *testing.T) {
	f := newInteractionFixture(t)
	f.status = tracking.NativeStatus{TaskID: f.value.ID, Candidates: []tracking.RunID{"run-ready"}}
	run := running(f.value.ID, Codex, "shipit-daemon", time.Minute)
	run.Labels.Run = "run-live"
	dispatched := running(f.value.ID, Claude, "shipit-task-1-claude-1", 12*time.Minute)
	dispatched.Labels.Conversation = claudeTalk
	m := openTalks(t, f, taskTalks(), nil, run, dispatched)
	for _, want := range []struct{ id, keys string }{
		{"conversation/claude/" + claudeTalk, "Keys 1 2 session x end ⏎ / r attach ? keys tab view esc back"},
		{"conversation/codex/" + codexTalk, "Keys 1 2 session x end ⏎ / r resume ? keys tab view esc back"},
		{"live/shipit-daemon", "Keys 1 2 session x end ⏎ / r attach ? keys tab view esc back"},
		{"native/run-ready", "Keys 1 2 session x end ⏎ / r open run ? keys tab view esc back"},
	} {
		equal(t, m.detail().selectedID(), want.id)
		equal(t, keysRow(t, m), want.keys)
		key(m, tea.KeyDown, 0)
	}
	// A candidate under held ownership is offered nothing.
	f.status.Last = &tracking.NativeSession{AttemptID: "attempt", State: tracking.NativeLaunchIntended}
	m = openTalks(t, f, taskTalks(), nil, run, dispatched)
	down(m, 3)
	equal(t, m.detail().selectedID(), "native/run-ready")
	equal(t, keysRow(t, m), "Keys 1 2 session x end ? keys tab view esc back")
	// Neither is an empty selection.
	key(m, tea.KeyUp, 0)
	equal(t, m.detail().selectedID(), "live/shipit-daemon")
	m.Update(sessionsListed{})
	equal(t, m.detail().selectedID(), "")
	equal(t, keysRow(t, m), "Keys ? keys tab view esc back")

	// A tab that is still loading offers nothing either.
	m.detail().loading = true
	if screen := visible(m); !strings.Contains(screen, "tab view") || strings.Contains(screen, "resume") {
		t.Fatalf("the loading tab names a resume:\n%s", screen)
	}
	m.detail().loading = false

	key(m, '?', 0)
	help := visible(m)
	contains(t, help, "Attach to the selected conversation while it runs, else review resuming it")
	contains(t, help, "An autopilot conversation opens its run's review when ready")
	contains(t, help, "A native run row attaches while it runs, else opens its run's review")
	for _, old := range []string{"Return to the selected conversation", "native session review"} {
		if strings.Contains(help, old) {
			t.Fatalf("the Keys overlay still says %q:\n%s", old, help)
		}
	}
}
