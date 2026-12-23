package overview

import (
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/contribyard/shipit/internal/conversations"
	"github.com/contribyard/shipit/internal/sessionhost"
	"github.com/contribyard/shipit/internal/tracking"
)

// autopilotTalks are a task's conversations with four autopilot runs: one
// live, one a verified native candidate, one the daemon still runs without
// a session, and one whose workspace was released; then a dispatched one.
func autopilotTalks() []conversations.Conversation {
	return []conversations.Conversation{
		{Harness: "codex", ID: "live-talk", Run: "run-live", Phase: "build", Title: "Live autopilot title", Dir: "/data/workspaces/p/run-live/checkout-run-live", Updated: fakeNow.Add(-time.Minute)},
		{Harness: "codex", ID: "ready-talk", Run: "run-ready", Phase: "build", Title: "Ready autopilot title", Dir: "/data/workspaces/p/run-ready/checkout-run-ready", Updated: fakeNow.Add(-5 * time.Minute)},
		{Harness: "claude", ID: "batch-talk", Run: "run-batch", Phase: "build", Title: "Batch autopilot title", Dir: "/data/workspaces/p/run-batch/checkout-run-batch", Updated: fakeNow.Add(-7 * time.Minute)},
		{Harness: "claude", ID: "gone-talk", Run: "run-gone", Phase: "shaping", Title: "Released autopilot title", Dir: "/data/workspaces/p/run-gone/checkout-run-gone", Updated: fakeNow.Add(-2 * time.Hour)},
		{Harness: "codex", ID: codexTalk, Phase: "build", Title: "Dispatched title", Dir: "/work/linked", Updated: fakeNow.Add(-49 * time.Hour)},
	}
}

func autopilotFixture(t *testing.T) (*interactionFixture, sessionhost.Session) {
	f := newInteractionFixture(t)
	f.value.Phase = tracking.PhaseBuild
	f.status = tracking.NativeStatus{
		TaskID:     f.value.ID,
		Candidates: []tracking.RunID{"run-ready"},
		Released:   []tracking.RunID{"run-gone"},
		History:    []tracking.RunID{"run-batch", "run-live"},
		CandidateDetails: map[tracking.RunID]tracking.NativeCandidateDetails{
			"run-live":  {Adapter: "codex", Phase: tracking.PhaseBuild, State: tracking.DaemonRunRunning, StartedAt: fakeNow.Add(-time.Minute)},
			"run-ready": {Adapter: "codex", Phase: tracking.PhaseBuild, StartedAt: fakeNow.Add(-6 * time.Minute)},
			"run-batch": {Adapter: "claude", Phase: tracking.PhaseBuild, State: tracking.DaemonRunRunning, StartedAt: fakeNow.Add(-8 * time.Minute)},
			"run-gone":  {Adapter: "claude", Phase: tracking.PhaseShaping, StartedAt: fakeNow.Add(-3 * time.Hour)},
		},
	}
	live := running(f.value.ID, Codex, "shipit-daemon", time.Minute)
	live.Labels.Run, live.Labels.Phase = "run-live", "build"
	return f, live
}

func TestTask74AutopilotConversationsAreRowsOfTheConversationsList(t *testing.T) {
	f, live := autopilotFixture(t)
	m, _ := talking(t, f, autopilotTalks(), nil, live)
	m.height = 60
	drain(m, m.showTab(m.detail(), talks))
	screen := visible(m)
	for _, want := range []string{
		"“Live autopilot title”",
		"/data/workspaces/p/run-live/checkout-run-live · live-talk",
		"“Ready autopilot title”",
		"“Released autopilot title”",
		// The daemon's own record is unchanged.
		"Daemon-recorded native runs",
		"Codex · live · run run-live",
		"Native · run run-ready",
		"Released · run run-gone · workspace released",
		"Claude · running · run run-batch",
	} {
		contains(t, screen, want)
	}
	// Each conversation's first line, whole.
	lines := tabLines(screen)
	for _, want := range []string{
		"› ● Codex · 1m ago · autopilot · live",
		"Codex · 5m ago · autopilot",
		"Claude · 7m ago · autopilot",
		"Claude · 2h ago · autopilot · workspace released",
		"Codex · 2d ago",
	} {
		if !slices.Contains(lines, want) {
			t.Fatalf("no row %q in:\n%s", want, screen)
		}
	}
	order := []string{"Live autopilot title", "Ready autopilot title", "Batch autopilot title", "Released autopilot title", "Dispatched title", "Daemon-recorded native runs"}
	left := strings.Join(lines, "\n")
	for i := 1; i < len(order); i++ {
		if strings.Index(left, order[i-1]) >= strings.Index(left, order[i]) {
			t.Fatalf("%q is not listed before %q:\n%s", order[i-1], order[i], screen)
		}
	}
	// Five conversations, the live run and the verified candidate.
	equal(t, m.detail().itemCount(), 7)
	assertOnlyStyles(t, m.View().Content)

	// Enter on a live autopilot conversation returns to its session.
	quits(t, key(m, tea.KeyEnter, 0))
	if m.Reattach() != live {
		t.Fatalf("reattach %+v", m.Reattach())
	}

	// A session of another harness with the run's label is not this
	// conversation's session.
	other := live
	other.Labels.Harness = string(Claude)
	m, _ = talking(t, f, autopilotTalks()[:1], nil, other)
	drain(m, m.showTab(m.detail(), talks))
	screen = visible(m)
	if !slices.Contains(tabLines(screen), "› Codex · 1m ago · autopilot") {
		t.Fatalf("another harness made the conversation live:\n%s", screen)
	}
}

// tabLines are the screen's lines left of the sidebar, trimmed.
func tabLines(screen string) []string {
	var lines []string
	for line := range strings.SplitSeq(screen, "\n") {
		left, _, _ := strings.Cut(line, "│")
		lines = append(lines, strings.TrimSpace(left))
	}
	return lines
}

// enterTalk selects the conversation at index on the Conversations tab and
// presses key.
func enterTalk(t *testing.T, m *Model, index int, press rune) tea.Cmd {
	t.Helper()
	drain(m, m.showTab(m.detail(), talks))
	for range index {
		key(m, tea.KeyDown, 0)
	}
	equal(t, m.detail().selectedID(), "conversation/"+autopilotTalks()[index].Harness+"/"+autopilotTalks()[index].ID)
	return key(m, press, 0)
}

func TestTask74EnterOnAnAutopilotCandidateOpensTheNativeReview(t *testing.T) {
	f, live := autopilotFixture(t)
	for _, press := range []rune{tea.KeyEnter, 'r'} {
		// The review of the run's own Native row.
		m, _ := talking(t, f, autopilotTalks(), nil, live)
		drain(m, m.showTab(m.detail(), talks))
		for range 6 {
			key(m, tea.KeyDown, 0)
		}
		equal(t, m.detail().selectedID(), "native/run-ready")
		key(m, tea.KeyEnter, 0)
		row := *m.detail().confirmation

		m, _ = talking(t, f, autopilotTalks(), nil, live)
		if cmd := enterTalk(t, m, 1, press); cmd != nil {
			t.Fatal("an autopilot conversation opened without a review")
		}
		c := m.detail().confirmation
		if c == nil || !c.chosen || len(c.items) != 1 || len(row.items) != 1 {
			t.Fatalf("native review: %+v", c)
		}
		got, want := c.items[0], row.items[0]
		if got.label != "Open native session" || got.session != want.session || got.subject != want.subject || got.revision != want.revision ||
			got.session.RunID != "run-ready" || got.reopen.Conversation.ID != "" {
			t.Fatalf("review %+v, want the native row's %+v", got, want)
		}
		contains(t, visible(m), "Open native session")
		if strings.Contains(visible(m), "Resume Codex conversation") {
			t.Fatal("an autopilot conversation offered the plain resume")
		}
		_ = key(m, 'y', 0)
		if got := m.Handoff(); got.RunID != "run-ready" || got.TaskID != f.value.ID || m.Reopen().TaskID != "" {
			t.Fatalf("native handoff %+v, reopen %+v", got, m.Reopen())
		}
	}

	// Held native ownership offers nothing, and no resume either.
	f.status.Last = &tracking.NativeSession{AttemptID: "attempt", State: tracking.NativeLaunchIntended}
	m, _ := talking(t, f, autopilotTalks(), nil, live)
	if cmd := enterTalk(t, m, 1, tea.KeyEnter); cmd != nil {
		t.Fatal("held ownership opened a session")
	}
	c := m.detail().confirmation
	if c == nil || c.chosen || len(c.items) != 0 || c.output != "A verified run and available native ownership are required." {
		t.Fatalf("held ownership offered %+v", c)
	}
	for _, press := range []rune{tea.KeyEnter, 'y'} {
		if key(m, press, 0) != nil || m.Reopen().TaskID != "" || m.Handoff().TaskID != "" {
			t.Fatal("held ownership resumed")
		}
	}
}

func TestTask74EnterOnAReleasedAutopilotConversationOffersNothing(t *testing.T) {
	f, live := autopilotFixture(t)
	for _, press := range []rune{tea.KeyEnter, 'r', 'a'} {
		m, _ := talking(t, f, autopilotTalks(), nil, live)
		m.height = 60
		if cmd := enterTalk(t, m, 3, press); cmd != nil {
			t.Fatal("a released autopilot conversation opened a session")
		}
		c := m.detail().confirmation
		if c == nil || c.chosen || len(c.items) != 0 {
			t.Fatalf("released run offered %+v", c)
		}
		contains(t, visible(m), "This run's workspace was released, so its conversation cannot be resumed.")
		for _, next := range []rune{tea.KeyEnter, 'y'} {
			if key(m, next, 0) != nil || m.Reopen().TaskID != "" || m.Handoff().TaskID != "" || m.Reattach().ID != "" {
				t.Fatal("a released autopilot conversation resumed")
			}
		}
		key(m, tea.KeyEsc, 0)
		if m.detail().confirmation != nil {
			t.Fatal("esc kept the explanation")
		}
	}

	// A run the daemon still records as running is not called released.
	m, _ := talking(t, f, autopilotTalks(), nil, live)
	if cmd := enterTalk(t, m, 2, tea.KeyEnter); cmd != nil {
		t.Fatal("a running batch run opened a session")
	}
	c := m.detail().confirmation
	if c == nil || c.chosen || len(c.items) != 0 || c.output != "A verified run and available native ownership are required." || m.Reopen().TaskID != "" {
		t.Fatalf("running batch run offered %+v", c)
	}

	// A dispatched conversation keeps its plain resume review.
	m, _ = talking(t, f, autopilotTalks(), nil, live)
	enterTalk(t, m, 4, tea.KeyEnter)
	if items := m.detail().confirmation.items; len(items) != 1 || items[0].reopen.Conversation.ID != codexTalk {
		t.Fatalf("dispatched conversation review %+v", items)
	}
}

func TestTask74AgentSidebarListsEachAutopilotRunOnce(t *testing.T) {
	f, live := autopilotFixture(t)
	m, _ := talking(t, f, autopilotTalks(), nil, live)
	m.height = 60
	view := visible(m)
	for _, want := range []string{
		"Agents · 2 running",
		// The live autopilot session keeps its one numbered row, with the
		// conversation's title.
		"[1] ● Codex · running · started 1m ago", "Live autopilot title",
		// Each daemon run keeps its single row.
		"● Claude · running · 8m ago", "◇ Codex · daemon run · 6m ago", "◇ Claude · Shaping · daemon run · 3h ago",
		// Only the dispatched conversation is an ended session.
		"○ Codex · ended 2d ago", "Dispatched title",
		"Current phase · Build · 2 sessions, 2 runs",
		"[v]  5 conversations, 4 daemon runs",
	} {
		contains(t, view, want)
	}
	if strings.Count(view, "○") != 1 {
		t.Fatalf("an autopilot conversation is also listed as an ended session:\n%s", view)
	}
	for _, title := range []string{"Live autopilot title", "Dispatched title"} {
		if strings.Count(view, title) != 1 {
			t.Fatalf("%q is not listed once:\n%s", title, view)
		}
	}
	for _, title := range []string{"Batch autopilot title", "Released autopilot title", "Ready autopilot title"} {
		if strings.Contains(view, title) {
			t.Fatalf("the autopilot conversation %q is a sidebar row besides its daemon run:\n%s", title, view)
		}
	}
}
