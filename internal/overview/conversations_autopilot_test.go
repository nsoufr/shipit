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
// live, one ready to resume, one the daemon still runs without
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
	f.status = tracking.TaskRuns{
		TaskID:     f.value.ID,
		Candidates: []tracking.RunID{"run-ready"},
		Released:   []tracking.RunID{"run-gone"},
		History:    []tracking.RunID{"run-batch", "run-live"},
		CandidateDetails: map[tracking.RunID]tracking.RunDetails{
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
		"run run-live · live-talk",
		"“Ready autopilot title”",
		"“Released autopilot title”",
	} {
		contains(t, screen, want)
	}
	// A run whose conversation is listed is not repeated as a daemon run.
	for _, gone := range []string{"Daemon runs", "Codex · live · run run-live", "Codex · ready · run run-ready",
		"Released · run run-gone", "Claude · running · run run-batch"} {
		if strings.Contains(screen, gone) {
			t.Fatalf("%q repeats a listed conversation:\n%s", gone, screen)
		}
	}
	// Each conversation's first line, whole.
	lines := tabLines(screen)
	for _, want := range []string{
		"› ● Codex · autopilot · 1m ago · live",
		"◇ Codex · autopilot · 5m ago · ready",
		"◇ Claude · autopilot · 7m ago · no continuation",
		"◇ Claude · autopilot · 2h ago · released",
		"Codex · 2d ago",
	} {
		if !slices.Contains(lines, want) {
			t.Fatalf("no row %q in:\n%s", want, screen)
		}
	}
	order := []string{"Live autopilot title", "Ready autopilot title", "Batch autopilot title", "Released autopilot title", "Dispatched title"}
	left := strings.Join(lines, "\n")
	for i := 1; i < len(order); i++ {
		if strings.Index(left, order[i-1]) >= strings.Index(left, order[i]) {
			t.Fatalf("%q is not listed before %q:\n%s", order[i-1], order[i], screen)
		}
	}
	// Five conversations; their runs are no rows of their own.
	equal(t, m.detail().itemCount(), 5)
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
	if !slices.Contains(tabLines(screen), "› ◇ Codex · autopilot · 1m ago · no continuation") {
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

func TestTask81EnterOnAReadyAutopilotConversationResumesItsRun(t *testing.T) {
	f, live := autopilotFixture(t)
	for _, press := range []rune{tea.KeyEnter, 'r'} {
		// The review of the run's own row, which is listed while the
		// conversations are not.
		m, _ := talking(t, f, autopilotTalks(), nil, live)
		drain(m, m.showTab(m.detail(), talks))
		m.detail().talks = nil
		key(m, tea.KeyDown, 0)
		equal(t, m.detail().selectedID(), "run/run-ready")
		key(m, tea.KeyEnter, 0)
		row := *m.detail().confirmation

		m, _ = talking(t, f, autopilotTalks(), nil, live)
		m.SetLaunchNote(func(h Harness) string { return "note for " + h.Name() })
		if cmd := enterTalk(t, m, 1, press); cmd != nil {
			t.Fatal("an autopilot conversation opened without a review")
		}
		c := m.detail().confirmation
		if c == nil || !c.chosen || len(c.items) != 1 || len(row.items) != 1 {
			t.Fatalf("run review: %+v", c)
		}
		got, want := c.items[0], row.items[0]
		request := Reopen{ProjectID: owner, TaskID: f.value.ID, Conversation: autopilotTalks()[1], Phase: tracking.PhaseBuild,
			Run: "run-ready", Revision: f.value.Revision}
		if got.label != "Resume Codex conversation" || got.subject != want.subject || got.label != want.label || got.reopen != request {
			t.Fatalf("review %+v, want that of the run's row %+v", got, want)
		}
		// The row knows no transcript; both name the same run and revision.
		request.Conversation = conversations.Conversation{Harness: "codex"}
		equal(t, want.reopen, request)
		screen := strings.Join(strings.Fields(visible(m)), " ")
		contains(t, screen, "Autopilot run run-ready · task task-1 · revision")
		contains(t, screen, "note for Codex")
		contains(t, screen, "in the run's own checkout")
		quits(t, key(m, 'y', 0))
		if got := m.Reopen(); got.Run != "run-ready" || got.Revision != f.value.Revision || got.TaskID != f.value.ID {
			t.Fatalf("reopen %+v", got)
		}
		m.ReturnFromSession(nil, "")
		if m.Reopen().TaskID != "" || m.detail().output != "Codex session ended" {
			t.Fatalf("after the session ended: %+v %q", m.Reopen(), m.detail().output)
		}
	}

	// A run whose session is open is attached to, not reopened.
	opened := running(f.value.ID, Codex, "shipit-resume-run-ready", time.Minute)
	opened.Labels.Conversation = "ready-talk"
	m, _ := talking(t, f, autopilotTalks(), nil, live, opened)
	quits(t, enterTalk(t, m, 1, tea.KeyEnter))
	if m.Reattach() != opened || m.Reopen().TaskID != "" {
		t.Fatalf("reattach %+v, reopen %+v", m.Reattach(), m.Reopen())
	}

	// Without tmux nothing holds the workspace, so nothing opens.
	m, _ = talking(t, f, autopilotTalks(), nil)
	m.SetSessions(nil, "")
	enterTalk(t, m, 1, tea.KeyEnter)
	if c := m.detail().confirmation; c == nil || c.chosen || len(c.items) != 0 || c.output != runNeedsTmux {
		t.Fatalf("without tmux: %+v", c)
	}
	for _, press := range []rune{tea.KeyEnter, 'y'} {
		if key(m, press, 0) != nil || m.Reopen().TaskID != "" {
			t.Fatal("a run reopened without tmux")
		}
	}
}

func TestTask74EnterOnAReleasedAutopilotConversationOffersNothing(t *testing.T) {
	f, live := autopilotFixture(t)
	for _, press := range []rune{tea.KeyEnter, 'r'} {
		m, _ := talking(t, f, autopilotTalks(), nil, live)
		m.height = 60
		if cmd := enterTalk(t, m, 3, press); cmd != nil {
			t.Fatal("a released autopilot conversation opened a session")
		}
		// Its row already says why: nothing opens, not even an explanation.
		if c := m.detail().confirmation; c != nil {
			t.Fatalf("released run opened %+v", c)
		}
		contains(t, visible(m), "cannot be resumed · workspace released")
		for _, next := range []rune{tea.KeyEnter, 'y'} {
			if key(m, next, 0) != nil || m.Reopen().TaskID != "" || m.Reattach().ID != "" {
				t.Fatal("a released autopilot conversation resumed")
			}
		}
	}

	// A run the daemon still records as running is not called released.
	m, _ := talking(t, f, autopilotTalks(), nil, live)
	if cmd := enterTalk(t, m, 2, tea.KeyEnter); cmd != nil {
		t.Fatal("a running batch run opened a session")
	}
	c := m.detail().confirmation
	if c == nil || c.chosen || len(c.items) != 0 || c.output != "This run cannot be reopened: running." || m.Reopen().TaskID != "" {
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

// notReleasedFixture has autopilot conversations of runs the daemon does
// not list as released: two history states, a run it still records as
// running, a run its status does not list, and one that borrowed the main
// checkout. Two more it lists as released, one in the main checkout.
func notReleasedFixture(t *testing.T) (*interactionFixture, []conversations.Conversation) {
	f := newInteractionFixture(t)
	f.value.Phase = tracking.PhaseBuild
	f.status = tracking.TaskRuns{
		TaskID:   f.value.ID,
		Released: []tracking.RunID{"run-gone", "run-main-gone"},
		History:  []tracking.RunID{"run-unavailable", "run-uncertain", "run-batch"},
		CandidateDetails: map[tracking.RunID]tracking.RunDetails{
			"run-uncertain":   {Adapter: "codex", Phase: tracking.PhaseBuild, State: tracking.DaemonRunUncertain, StartedAt: fakeNow.Add(-time.Minute)},
			"run-unavailable": {Adapter: "codex", Phase: tracking.PhaseBuild, State: tracking.DaemonRunUnavailable, StartedAt: fakeNow.Add(-2 * time.Minute)},
			"run-batch":       {Adapter: "codex", Phase: tracking.PhaseBuild, State: tracking.DaemonRunRunning, StartedAt: fakeNow.Add(-3 * time.Minute)},
			"run-gone":        {Adapter: "codex", Phase: tracking.PhaseBuild, StartedAt: fakeNow.Add(-6 * time.Minute)},
			"run-main-gone":   {Adapter: "codex", Phase: tracking.PhaseBuild, StartedAt: fakeNow.Add(-7 * time.Minute)},
		},
	}
	talk := func(run, dir string, minutes int) conversations.Conversation {
		return conversations.Conversation{Harness: "codex", ID: run + "-talk", Run: run, Phase: "build", Title: run + " title", Dir: dir,
			Updated: fakeNow.Add(-time.Duration(minutes) * time.Minute)}
	}
	return f, []conversations.Conversation{
		talk("run-uncertain", "/data/workspaces/p/run-uncertain/checkout-run-uncertain", 1),
		talk("run-unavailable", "/data/workspaces/p/run-unavailable/checkout-run-unavailable", 2),
		talk("run-batch", "/data/workspaces/p/run-batch/checkout-run-batch", 3),
		talk("run-unknown", "/data/workspaces/p/run-unknown/checkout-run-unknown", 4),
		talk("run-main", "/work/repo", 5),
		talk("run-gone", "/data/workspaces/p/run-gone/checkout-run-gone", 6),
		talk("run-main-gone", "/work/repo", 7),
	}
}

func TestTask74OnlyARunTheDaemonListsAsReleasedIsCalledReleased(t *testing.T) {
	f, items := notReleasedFixture(t)
	m, _ := talking(t, f, items, nil)
	m.height = 80
	drain(m, m.showTab(m.detail(), talks))
	screen := visible(m)
	lines := tabLines(screen)
	for _, want := range []string{
		"› ◇ Codex · autopilot · 1m ago · no continuation",
		"◇ Codex · autopilot · 2m ago · no continuation",
		"◇ Codex · autopilot · 3m ago · no continuation",
		"◇ Codex · autopilot · 4m ago · no continuation",
		"◇ Codex · autopilot · 5m ago · no continuation",
		"◇ Codex · autopilot · 6m ago · released",
		"◇ Codex · autopilot · 7m ago · released",
	} {
		if !slices.Contains(lines, want) {
			t.Fatalf("no row %q in:\n%s", want, screen)
		}
	}
	// Only the two released conversations say so, each once on its first
	// line and once in its explanation; their runs are not repeated below.
	left := strings.Join(lines, "\n")
	equal(t, strings.Count(left, "· released"), 2)
	equal(t, strings.Count(left, "cannot be resumed · workspace released"), 2)
	equal(t, strings.Count(left, "workspace released"), 2)
	if strings.Contains(left, "Daemon runs") {
		t.Fatalf("the daemon section repeats listed conversations:\n%s", screen)
	}

	const unlisted = "This run cannot be reopened: the daemon lists no verified conversation with a ready workspace for it."
	details := f.status.CandidateDetails["run-unavailable"]
	details.Outcome, details.Reason = tracking.RunFailed, "harness could not start"
	f.status.CandidateDetails["run-unavailable"] = details
	reasons := []string{"This run cannot be reopened: process status uncertain.",
		"This run cannot be reopened: continuation unavailable · harness could not start.",
		"This run cannot be reopened: running.", unlisted, unlisted}
	for i, c := range items {
		for _, press := range []rune{tea.KeyEnter, 'r'} {
			m, _ := talking(t, f, items, nil)
			m.height = 80
			drain(m, m.showTab(m.detail(), talks))
			for range i {
				key(m, tea.KeyDown, 0)
			}
			equal(t, m.detail().selectedID(), "conversation/codex/"+c.ID)
			if cmd := key(m, press, 0); cmd != nil {
				t.Fatalf("%s opened a session", c.ID)
			}
			got := m.detail().confirmation
			if i >= 5 {
				// A released conversation opens nothing.
				if got != nil || strings.Contains(visible(m), "cannot be reopened") {
					t.Fatalf("%s opened %+v", c.ID, got)
				}
			} else {
				if got == nil || got.chosen || len(got.items) != 0 || got.output != reasons[i] {
					t.Fatalf("%s offered %+v, want %q", c.ID, got, reasons[i])
				}
				contains(t, visible(m), "This run cannot be reopened")
			}
			for _, next := range []rune{tea.KeyEnter, 'y'} {
				if key(m, next, 0) != nil || m.Reopen().TaskID != "" || m.Reattach().ID != "" {
					t.Fatalf("%s resumed", c.ID)
				}
			}
		}
	}

	// A live session of a run the daemon lists as released is live.
	live := running(f.value.ID, Codex, "shipit-daemon", time.Minute)
	live.Labels.Run = "run-gone"
	m, _ = talking(t, f, items, nil, live)
	m.height = 80
	drain(m, m.showTab(m.detail(), talks))
	if lines := tabLines(visible(m)); !slices.Contains(lines, "● Codex · autopilot · 6m ago · live") {
		t.Fatalf("a live run is called released:\n%s", visible(m))
	}
}

// keysRow is the footer's Keys row.
func keysRow(t *testing.T, m *Model) string {
	t.Helper()
	for line := range strings.SplitSeq(visible(m), "\n") {
		if strings.HasPrefix(line, "Keys") {
			return strings.Join(strings.Fields(line), " ")
		}
	}
	t.Fatalf("no Keys row in:\n%s", visible(m))
	return ""
}

func TestTask74KeysRowSaysWhatEnterDoesOnAnAutopilotConversation(t *testing.T) {
	f, live := autopilotFixture(t)
	m, _ := talking(t, f, autopilotTalks(), nil, live)
	m.height = 60
	drain(m, m.showTab(m.detail(), talks))
	for i, want := range []string{
		// The live run, the verified candidate, the batch run, the
		// released run and the dispatched conversation.
		"Keys 1 session x end ⏎ / r attach ? keys tab view esc back",
		"Keys 1 session x end ⏎ / r open run ? keys tab view esc back",
		"Keys 1 session x end ? keys tab view esc back",
		"Keys 1 session x end ? keys tab view esc back",
		"Keys 1 session x end ⏎ / r resume ? keys tab view esc back",
	} {
		equal(t, m.detail().selectedID(), "conversation/"+autopilotTalks()[i].Harness+"/"+autopilotTalks()[i].ID)
		equal(t, keysRow(t, m), want)
		key(m, tea.KeyDown, 0)
	}
	key(m, '?', 0)
	contains(t, visible(m), "Attach to the selected conversation while it runs, else review resuming it")
	contains(t, visible(m), "An autopilot conversation resumes when its run is ready")
}
