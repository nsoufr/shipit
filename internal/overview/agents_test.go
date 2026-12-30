package overview

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/contribyard/shipit/internal/conversations"
	"github.com/contribyard/shipit/internal/flow"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/sessionhost"
	"github.com/contribyard/shipit/internal/tracking"
)

func TestAgentFrameAndSessionNumber(t *testing.T) {
	f := newInteractionFixture(t)
	m := openFixture(t, f, detailLocation{owner: owner, task: f.value.ID})
	m.live = []sessionhost.Session{{ID: "session-1", Labels: sessionhost.Labels{
		Project: string(owner), Task: string(f.value.ID), Harness: "codex",
	}}}
	for _, width := range []int{99, 100} {
		_, _ = m.Update(tea.WindowSizeMsg{Width: width, Height: 24})
		if width < sidebarThreshold {
			// The narrow sidebar is one line until A expands it.
			key(m, 'A', 0)
		}
		rows := detailScreen(m)
		contains(t, rows[2], "Agents · 1 running")
		equal(t, ansi.StringWidth(strings.Split(rows[2], "Agents")[0]), map[int]int{99: 0, 100: 58}[width])
		contains(t, strings.Join(rows, "\n"), "[1] ● Codex · phase unknown")
		contains(t, rows[len(rows)-1], "Keys")
	}
	quits(t, key(m, '1', 0))
	equal(t, m.Reattach().ID, "session-1")
}

func TestAgentSidebarUsesRecordedPhasesAndTitles(t *testing.T) {
	f := newInteractionFixture(t)
	f.value.Phase = tracking.PhaseBuild
	f.status.Candidates = []tracking.RunID{"current", "historical", "legacy"}
	f.status.CandidateDetails = map[tracking.RunID]tracking.RunDetails{
		"current":    {Adapter: "codex", Phase: tracking.PhaseBuild, StartedAt: fakeNow.Add(-32 * time.Minute)},
		"historical": {Adapter: "mock", Phase: "retired", StartedAt: fakeNow.Add(-time.Hour)},
	}
	items := []conversations.Conversation{
		{ID: "live-claude", Harness: "claude", Phase: "shaping", Title: "A long Claude title containing enough words to continue onto another line", Updated: fakeNow},
		{ID: "other-claude", Harness: "claude", Title: "A manual conversation", Updated: fakeNow},
		{ID: "past-codex", Harness: "codex", Phase: "retired", Summary: "Old named prompt", Updated: fakeNow.Add(-5 * time.Minute)},
		{ID: "ended-claude", Harness: "claude", Phase: "build", Title: "Ended current conversation", Updated: fakeNow.Add(-time.Minute)},
	}
	latest := running(f.value.ID, Codex, "latest", time.Minute)
	latest.Labels.Phase = "retired"
	current := running(f.value.ID, Claude, "current", 7*time.Minute)
	current.Labels.Phase, current.Labels.Conversation = "build", "live-claude"
	m, _ := talking(t, f, items, nil, latest, current)
	m.height = 34
	view := visible(m)
	for _, want := range []string{
		"Agents · 2 running", "Current phase · Build", "2 sessions, 1 run",
		"[1] ● Claude · running · started 7m ago", "A long Claude title containing enough",
		"words to continue onto another line", "○ Claude · ended 1m ago", "Ended current conversation",
		"◇ Codex · daemon run · 32m ago", "Past phases · 5", "[2] ● Codex · retired",
		"○ Codex · retired · ended 5m ago", "Old named prompt", "○ Claude · phase unknown",
		"◇ mock · retired · daemon run", "◇ Harness unknown · phase unknown",
		"[v]  4 conversations, 3 daemon runs", "[x]  End a session",
	} {
		contains(t, view, want)
	}
	if strings.Index(view, "[1] ● Claude") >= strings.Index(view, "[2] ● Codex") {
		t.Fatal("the sidebar sorted by age ahead of phase")
	}
	if strings.Count(view, "A long Claude title") != 1 {
		t.Fatal("the live conversation appeared as an ended conversation")
	}
	baseline := visible(m)
	for _, p := range []Palette{PaletteANSI16, PaletteTrueColor, PaletteNoColor} {
		m.SetPalette(p)
		view := m.View().Content
		equal(t, visible(m), baseline)
		contains(t, view, m.tint("●", toneSuccess))
		contains(t, view, m.keyBlock("s"))
		assertOnlyStyles(t, view)
	}
	if _, params := sgrUse(m.View().Content); slices.Contains(params, "32") || slices.Contains(params, "35") {
		t.Fatalf("sidebar retained colour under NO_COLOR: %q", params)
	}
	if key(m, '9', 0) != nil || m.Reattach().ID != "" {
		t.Fatal("an unavailable session number attached")
	}
	quits(t, key(m, '1', 0))
	equal(t, m.Reattach().ID, "current")
	if len(f.writes) != 0 {
		t.Fatal("viewing or returning to a session wrote a task record")
	}
}

func TestAgentSidebarFoldsNonRunningRowsAndKeepsNineKeys(t *testing.T) {
	f := newInteractionFixture(t)
	var items []conversations.Conversation
	for i := range 10 {
		items = append(items, conversations.Conversation{
			ID: fmt.Sprintf("current-%d", i), Harness: "codex", Phase: string(f.value.Phase),
			Title: "Current ended session", Updated: fakeNow,
		}, conversations.Conversation{
			ID: fmt.Sprintf("old-%d", i), Harness: "claude", Phase: "build",
			Title: "Past ended session", Updated: fakeNow,
		})
	}
	var sessions []sessionhost.Session
	for i := range 11 {
		s := running(f.value.ID, Codex, fmt.Sprintf("session-%d", i), time.Duration(i)*time.Minute)
		if i%2 == 0 {
			s.Labels.Phase = "build"
		} else {
			s.Labels.Phase = string(f.value.Phase)
		}
		sessions = append(sessions, s)
	}
	m, _ := talking(t, f, items, nil, sessions...)
	m.height = 46
	contains(t, visible(m), "▸ Past phases · 16")
	contains(t, visible(m), "Current ended session")
	m.height = 27
	contains(t, visible(m), "▸ 10 ended sessions, 0 runs")
	contains(t, visible(m), "+2 more · r lists all")
	m.width, m.height = 120, 17
	for i := 1; i <= 9; i++ {
		contains(t, visible(m), fmt.Sprintf("[%d] ●", i))
	}
	contains(t, visible(m), "+2 more · r lists all")
	contains(t, visible(m), "Keys")
	m.width = 99
	key(m, 'A', 0)
	for i := 1; i <= 9; i++ {
		contains(t, visible(m), fmt.Sprintf("[%d] ●", i))
	}
	contains(t, visible(m), "+2 more · r lists all")
	if key(m, 'r', 0) != nil {
		t.Fatal("r did not open the complete session chooser")
	}
	equal(t, len(m.detail().confirmation.items), len(sessions))
	_, help := m.helpKeys()
	contains(t, strings.Join(help, "\n"), "Choose a session")
	key(m, tea.KeyEscape, 0)
	key(m, 'x', 0)
	equal(t, len(m.detail().confirmation.items), len(sessions))
	key(m, tea.KeyDown, 0)
	key(m, tea.KeyEnter, 0)
	equal(t, m.detail().confirmation.items[1].end.ID, sessions[1].ID)
	key(m, tea.KeyEscape, 0)
	drain(m, m.showTab(m.detail(), talks))
	key(m, 'r', 0)
	equal(t, m.detail().confirmation.items[0].reopen.Conversation.ID, items[0].ID)
}

func TestWorkflowFooterFitsAvailableChoices(t *testing.T) {
	f := newInteractionFixture(t)
	m := openFixture(t, f, detailLocation{owner: owner, task: f.value.ID})
	// The first offered action of the summary is Move card.
	offered := append(m.actions(m.detail()).items[:1],
		intent{label: "Stop session", end: sessionhost.Session{ID: "active"}},
		intent{label: "Review a detailed action taking more room"})
	equal(t, offered[0].label, "Move card")
	m.width = 140
	wide := m.workflowFooter(offered)
	contains(t, wide, m.workflowKey("a2")+" "+m.tint("Stop session", toneFailure))
	contains(t, ansi.Strip(wide), "[a3] Review a detailed action taking more room")
	contains(t, wide, m.tint("g moves too · the others ask to confirm", toneDim))
	m.width = 95
	narrow := ansi.Strip(m.workflowFooter(offered))
	contains(t, narrow, "[a] Move card  [a] More workflow actions")
	contains(t, narrow, "g moves too · the others ask to confirm")
	if strings.Contains(narrow, "Stop session") {
		t.Fatalf("overflowed action remained in %q", narrow)
	}
	// The note yields before the first action folds under More.
	m.width = 76
	narrow = ansi.Strip(m.workflowFooter(offered))
	contains(t, narrow, "[a] Move card  [a2] Stop session  [a] More workflow actions")
	lacks(t, narrow, "g moves too")
	lacks(t, narrow, "Review a detailed action")

	// Without Move card every offered action asks to confirm.
	m.width = 120
	rest := m.workflowFooter(offered[1:])
	contains(t, rest, m.tint("each asks to confirm", toneDim))
	lacks(t, ansi.Strip(rest), "g moves too")
	m.width = 76
	narrow = ansi.Strip(m.workflowFooter(offered[1:]))
	contains(t, narrow, "[a] Stop session  [a] More workflow actions")
	contains(t, narrow, "each asks to confirm")
	lacks(t, narrow, "Review a detailed action")
}

func TestAgentFooterDigitReviewsAndArtifacts(t *testing.T) {
	f := newInteractionFixture(t)
	m := openFixture(t, f, detailLocation{owner: owner, task: f.value.ID})
	m.detail().flow.Definition.Phases[1].Skills["shipit-investigate"] = "shipit-investigate/SKILL.md"
	m.detail().flow.Definition.Phases[1].Autopilot = &flow.Autopilot{Skill: "shipit-shape", Harness: "claude"}
	contains(t, visible(m), "s  shipit-shape · default   s2  shipit-investigate")
	key(m, '2', 0)
	if m.detail().confirmation != nil {
		t.Fatal("a skill digit was exposed outside its picker")
	}
	key(m, 's', 0)
	key(m, '9', 0)
	equal(t, m.detail().confirmation.chosen, false)
	key(m, '2', 0)
	contains(t, visible(m), "Run shipit-investigate in Claude")
	if m.Dispatch().TaskID != "" {
		t.Fatal("choosing a skill launched without review")
	}
	key(m, tea.KeyEscape, 0)
	contains(t, visible(m), "Actions  [a] Move card")
	key(m, 'a', 0)
	key(m, '1', 0)
	contains(t, visible(m), "┌─ Move card")
	key(m, tea.KeyEscape, 0)
	drain(m, m.showTab(m.detail(), artifacts))
	contains(t, visible(m), "0 daemon runs")
	if strings.Contains(visible(m), "[v]") || strings.Contains(visible(m), "Actions") {
		t.Fatal("Artifacts advertised a sidebar v shortcut or an unavailable action")
	}
	contains(t, visible(m), "v versions")
	drain(m, key(m, 'v', 0))
	contains(t, visible(m), "Artifact versions")
	contains(t, visible(m), "Agents · none running")

	// Multiple real inbox commands share the same chooser, keeping each
	// digit bound to the reviewed menu entry.
	m = openFixture(t, f, detailLocation{owner: owner, panel: inboxEntry, entry: f.item.ID})
	key(m, 'a', 0)
	key(m, '2', 0)
	c := m.detail().confirmation
	equal(t, c.chosen, true)
	equal(t, c.items[c.index].resolution.Disposition, tracking.InboxAcknowledged)
	if len(f.writes) != 0 {
		t.Fatal("an action digit wrote before confirmation")
	}
}

func TestSkillFooterKeepsPromptAndPickerWhenChoicesOverflow(t *testing.T) {
	f := newInteractionFixture(t)
	m := openFixture(t, f, detailLocation{owner: owner, task: f.value.ID})
	p := &m.detail().flow.Definition.Phases[1]
	for i := range 11 {
		p.Skills[fmt.Sprintf("long-project-skill-%02d", i)] = "unused/SKILL.md"
	}
	m.width = 99
	footer := detailScreen(m)[21]
	contains(t, footer, "+")
	contains(t, footer, "more")
	contains(t, footer, "s  long-project-skill-00")
	contains(t, footer, "c  custom prompt")
	contains(t, footer, "h  Claude Codex")
	key(m, 's', 0)
	equal(t, len(m.detail().confirmation.items), 12)
	m.detail().confirmation = nil
	m.width = 58
	footer = detailScreen(m)[21]
	contains(t, footer, "s  +12 more")
	contains(t, footer, "c  custom prompt")
	contains(t, footer, "h  Claude Codex")
}

func TestNumberedSessionsGiveRecordedPhasePriority(t *testing.T) {
	sessions := []sessionhost.Session{
		{ID: "current", Labels: sessionhost.Labels{Phase: "build"}},
		{ID: "past", Labels: sessionhost.Labels{Phase: "shaping"}, Started: fakeNow},
	}
	got := numberedSessions(sessions, tracking.PhaseBuild)
	equal(t, got[0].ID, "current")
	equal(t, sessions[1].ID, "past")
}

func TestAgentSidebarKeepsShortTerminalSessionIdentities(t *testing.T) {
	f := newInteractionFixture(t)
	var sessions []sessionhost.Session
	for i := range 11 {
		h := Claude
		if i%2 != 0 {
			h = Codex
		}
		s := running(f.value.ID, h, fmt.Sprintf("session-%d", i), time.Duration(i)*time.Minute)
		if i < 5 {
			s.Labels.Phase = string(f.value.Phase)
		}
		sessions = append(sessions, s)
	}
	for _, width := range []int{120, 99} {
		m, _ := talking(t, f, nil, nil, sessions...)
		_, _ = m.Update(tea.WindowSizeMsg{Width: width, Height: 8})
		if width < sidebarThreshold {
			key(m, 'A', 0)
		}
		contains(t, visible(m), "[1–9]")
		contains(t, visible(m), "r lists all")
		_, _ = m.Update(tea.WindowSizeMsg{Width: width, Height: 12})
		view := visible(m)
		for i, s := range sessions[:9] {
			contains(t, view, fmt.Sprintf("[%d] ● %s", i+1, sessionHarness(s)))
		}
		contains(t, view, "+2 more · r lists all")
		contains(t, view, "Keys")
		key(m, tea.KeyDown, 0)
		quits(t, key(m, '9', 0))
		equal(t, m.Reattach().ID, sessions[8].ID)
	}
	m, _ := talking(t, f, nil, nil, sessions[:8]...)
	_, _ = m.Update(tea.WindowSizeMsg{Width: 120, Height: 8})
	contains(t, visible(m), "[1–8] running sessions")
}

func TestAgentSidebarDistinguishesUnavailableAndIncompleteRunCounts(t *testing.T) {
	f := newInteractionFixture(t)
	f.statusErr = errors.New("runs fixture unavailable")
	for _, at := range []panel{summary, comments} {
		m := openFixture(t, f, detailLocation{panel: at, owner: owner, task: f.value.ID})
		view := visible(m)
		if at == summary {
			contains(t, view, "Task")
		} else {
			contains(t, view, "first")
		}
		contains(t, view, "Daemon runs unavailable")
		if strings.Contains(view, "None yet") || strings.Contains(view, "0 daemon runs") {
			t.Fatalf("failed run read claimed known empty runs: %s", view)
		}
	}
	f.statusErr = nil
	f.status.Candidates = []tracking.RunID{"known-run"}
	f.status.MoreCandidates = true
	m := openFixture(t, f, detailLocation{owner: owner, task: f.value.ID})
	view := visible(m)
	contains(t, view, "1+ daemon runs")
	contains(t, view, "Current phase")
	if strings.Contains(view, "None yet") || strings.Contains(view, "0 runs") {
		t.Fatalf("partial run read claimed an empty phase: %s", view)
	}
}

func TestSkillFooterListsSkillsBeyondSingleDigitShortcuts(t *testing.T) {
	f := newInteractionFixture(t)
	m := openFixture(t, f, detailLocation{owner: owner, task: f.value.ID})
	p := &m.detail().flow.Definition.Phases[1]
	for i := range 15 {
		p.Skills[fmt.Sprintf("skill-%02d", i)] = "unused/SKILL.md"
	}
	m.width = 400
	for i := range 15 {
		contains(t, visible(m), fmt.Sprintf("skill-%02d", i))
	}
	view := visible(m)
	contains(t, view, "s9  skill-07")
	contains(t, view, "c  custom prompt")
	contains(t, view, "h  Claude Codex")
	for _, unexpected := range []string{"s10", "+7 more"} {
		if strings.Contains(view, unexpected) {
			t.Fatalf("wide footer showed %q", unexpected)
		}
	}
	key(m, 's', 0)
	equal(t, len(m.detail().confirmation.items), 16)
	key(m, '9', 0)
	contains(t, visible(m), "Run skill-07 in Claude")
}

func TestAgentSidebarRetainsKnownLaunchSettingsWhenDispatchBlocked(t *testing.T) {
	f := newInteractionFixture(t)
	m := openFixture(t, f, detailLocation{owner: owner, task: f.value.ID})
	m.SetDispatchCheck(func(project.ID, Harness) (string, string) {
		return "/fixture/worktree", "Claude is missing from PATH"
	})
	m.SetLaunchProfile(func(project.ID, Harness, tracking.Phase) string {
		return "opus · effort high"
	})
	m.SetLaunchNote(func(Harness) string {
		t.Fatal("blocked dispatch probed harness capabilities")
		return ""
	})
	view := visible(m)
	contains(t, view, "In /fixture/worktree")
	contains(t, view, "Claude · opus · effort high")
	contains(t, view, "Claude is missing from PATH")
}

func TestAgentSidebarReportsConversationDiscoveryState(t *testing.T) {
	f := newInteractionFixture(t)
	m := openFixture(t, f, detailLocation{owner: owner, task: f.value.ID})
	contains(t, visible(m), "Conversations unavailable")
	m.SetConversations(func(context.Context, project.ID, tracking.TaskID) ([]conversations.Conversation, error) {
		return nil, errors.New("conversation fixture unavailable")
	})
	contains(t, visible(m), "Reading conversations…")
	drain(m, m.listConversations(m.detail()))
	view := visible(m)
	contains(t, view, "Conversations unavailable")
	if strings.Contains(view, "0 conversations") || strings.Contains(view, "None yet") {
		t.Fatalf("failed discovery claimed known empty conversations: %s", view)
	}
}

func TestAgentSidebarMarksFoldedPartialCounts(t *testing.T) {
	f := newInteractionFixture(t)
	f.status.MoreCandidates = true
	var items []conversations.Conversation
	for i := range 14 {
		items = append(items, conversations.Conversation{ID: fmt.Sprintf("fixture-%d", i), Phase: string(f.value.Phase), Title: "An ended conversation"})
	}
	items = append(items, conversations.Conversation{ID: "older", Phase: "build", Title: "A past conversation"})
	m, _ := talking(t, f, items, nil)
	contains(t, visible(m), "▸ 14 ended sessions, 0 runs listed")
	contains(t, visible(m), "▸ Past phases · 1+")
}

func TestTask60StackedSidebarReservesMainRows(t *testing.T) {
	f := newInteractionFixture(t)
	var items []conversations.Conversation
	for i := range 30 {
		phase := string(f.value.Phase)
		if i%2 == 0 {
			phase = "build"
		}
		items = append(items, conversations.Conversation{ID: fmt.Sprint(i), Harness: "codex", Phase: phase, Title: "A recorded title"})
	}
	session := running(f.value.ID, Codex, "active", time.Minute)
	session.Labels.Phase = string(f.value.Phase)
	m, _ := talking(t, f, items, nil, session)
	m.width = 99
	// Collapsed, the sidebar is one line; A stacks it above the content.
	equal(t, len(m.detailLayout(m.detail(), len(m.detailHeader(m.detail()))).side), 1)
	key(m, 'A', 0)
	for _, size := range []struct{ height, main int }{{30, 12}, {24, 9}} {
		m.height = size.height
		frame := m.detailLayout(m.detail(), len(m.detailHeader(m.detail())))
		// The pinned identity rows are main-column rows too.
		if main := frame.height + len(frame.pinned); main < size.main {
			t.Errorf("99×%d left %d main rows, want at least %d", size.height, main, size.main)
		}
		contains(t, ansi.Strip(strings.Join(frame.side, "\n")), "[1] ●")
	}
}

func TestTask60HelpDescribesFooterShortcuts(t *testing.T) {
	f := newInteractionFixture(t)
	m := openFixture(t, f, detailLocation{owner: owner, task: f.value.ID})
	check := func(wants ...string) {
		_, keys := m.helpKeys()
		for _, want := range wants {
			contains(t, strings.Join(keys, "\n"), want)
		}
	}
	check("1–9", "+N more · r lists all", "every running session", "digit in the skill picker", "digit in the action menu", "except Artifacts")
	drain(m, m.showTab(m.detail(), artifacts))
	check("Browse versions")
	drain(m, m.showTab(m.detail(), talks))
	check("selected conversation")
}

func TestTask60PartialConversationCounts(t *testing.T) {
	for _, items := range [][]conversations.Conversation{nil, {{ID: "found", Phase: "build"}}} {
		f := newInteractionFixture(t)
		m, _ := talking(t, f, items, context.DeadlineExceeded)
		view := visible(m)
		contains(t, view, fmt.Sprintf("%d+ conversations", len(items)))
		if strings.Contains(view, "None yet") {
			t.Fatal("partial discovery displayed a definitive empty state")
		}
		drain(m, m.showTab(m.detail(), talks))
		contains(t, visibleMain(m), "partial")
	}
}

func TestTask60SidebarRunsFollowStartTime(t *testing.T) {
	f := newInteractionFixture(t)
	f.status.Candidates = []tracking.RunID{"a", "b", "c"}
	f.status.CandidateDetails = map[tracking.RunID]tracking.RunDetails{
		"a": {Phase: f.value.Phase, Adapter: "claude"},
		"b": {Phase: f.value.Phase, Adapter: "claude", StartedAt: fakeNow.Add(-time.Hour)},
		"c": {Phase: f.value.Phase, Adapter: "codex", StartedAt: fakeNow.Add(-time.Minute)},
	}
	m, _ := talking(t, f, nil, nil)
	m.height = 40
	view := visible(m)
	newest, older, unknown := strings.Index(view, "Codex · daemon run · 1m ago"), strings.Index(view, "Claude · daemon run · 1h ago"), strings.Index(view, "Claude · daemon run · time unknown")
	if newest < 0 || older <= newest || unknown <= older {
		t.Fatalf("runs were not newest first with unknown last: %s", view)
	}
}

func TestTask60ConversationReturnWithElevenSessions(t *testing.T) {
	f := newInteractionFixture(t)
	items := taskTalks()
	var sessions []sessionhost.Session
	for i := range 11 {
		sessions = append(sessions, running(f.value.ID, Claude, fmt.Sprintf("session-%d", i), time.Duration(i)*time.Minute))
	}
	sessions[10].Labels.Conversation = items[0].ID
	m, _ := talking(t, f, items, nil, sessions...)
	drain(m, m.showTab(m.detail(), talks))
	quits(t, key(m, 'r', 0))
	equal(t, m.Reattach().ID, sessions[10].ID)
	key(m, tea.KeyDown, 0)
	key(m, 'r', 0)
	equal(t, m.detail().confirmation.items[0].reopen.Conversation.ID, items[1].ID)
}

func TestReleasedDaemonRunsStayListedWithoutBeingOffered(t *testing.T) {
	f := newInteractionFixture(t)
	f.value.Phase = tracking.PhaseBuild
	f.status.Candidates = []tracking.RunID{"ready-run"}
	f.status.Released = []tracking.RunID{"released-run"}
	f.status.CandidateDetails = map[tracking.RunID]tracking.RunDetails{
		"ready-run":    {Adapter: "codex", Phase: tracking.PhaseBuild, StartedAt: fakeNow.Add(-32 * time.Minute)},
		"released-run": {Adapter: "claude", Phase: tracking.PhaseBuild, StartedAt: fakeNow.Add(-5 * time.Minute)},
	}
	m := openFixture(t, f, detailLocation{owner: owner, task: f.value.ID})
	m.height = 34
	view := visible(m)
	contains(t, view, "2 daemon runs")
	newer, older := strings.Index(view, "◇ Claude · daemon run · 5m ago"), strings.Index(view, "◇ Codex · daemon run · 32m ago")
	if newer < 0 || older < newer {
		t.Fatalf("released run is not listed with the ready run, newest first: %s", view)
	}

	// Only the ready run is selectable on the Conversations tab.
	m = openFixture(t, f, detailLocation{panel: talks, owner: owner, task: f.value.ID})
	m.height = 34
	contains(t, visible(m), "released-run · workspace released")
	equal(t, m.detail().itemCount(), 1)

	f.status.Candidates, f.status.MoreReleased = nil, true
	delete(f.status.CandidateDetails, "ready-run")
	m = openFixture(t, f, detailLocation{panel: talks, owner: owner, task: f.value.ID})
	m.height = 34
	view = visible(m)
	for _, want := range []string{"1+ daemon runs", "No verified continuation with a ready workspace",
		"Released · run released-run · workspace released", "More ready or released runs are recorded."} {
		contains(t, view, want)
	}
	equal(t, m.detail().itemCount(), 0)
}
