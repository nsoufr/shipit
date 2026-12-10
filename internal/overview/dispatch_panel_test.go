package overview

import (
	"errors"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/skills"
	"github.com/contribyard/shipit/internal/tracking"
)

// blockClaude is a dispatch check under which only Codex can open here.
func blockClaude(t *testing.T, m *Model, reason string) *[]Harness {
	t.Helper()
	var asked []Harness
	m.SetDispatchCheck(func(id project.ID, h Harness) (string, string) {
		if id != owner {
			t.Fatalf("dispatch checked for %s", id)
		}
		asked = append(asked, h)
		if h == Claude {
			return "", reason
		}
		return "", ""
	})
	return &asked
}

// The panel and the review name the directory the harness starts in.
func TestDispatchPanelAndReviewNameTheDirectory(t *testing.T) {
	f := newInteractionFixture(t)
	f.value.Phase = tracking.PhaseBacklog
	m := openFixture(t, f, detailLocation{owner: owner, task: f.value.ID})
	m.SetDispatchCheck(func(project.ID, Harness) (string, string) { return "~/dev/fixture\x1b[31m", "" })
	rows := detailScreen(m)
	equal(t, rows[1], "╭─ Dispatch → Claude "+strings.Repeat("─", 44)+"╮")
	equal(t, rows[2], "│ In ~/dev/fixture [31m"+strings.Repeat(" ", 42)+"│")
	equal(t, rows[3], "│ [s]  Run skill  shipit-investigate"+strings.Repeat(" ", 29)+"│")
	contains(t, m.View().Content, paint("In ~/dev/fixture [31m", sgrFaint))
	assertOnlyStyles(t, m.View().Content)
	key(m, 's', 0)
	contains(t, visible(m), "Opens Claude in ~/dev/fixture [31m and returns on exit.")
	key(m, tea.KeyEnter, 0)
	// The request keeps the directory as checked; only the display is sanitized.
	if got := m.Dispatch(); got.Dir != "~/dev/fixture\x1b[31m" || got.Skill != "shipit-investigate" {
		t.Fatalf("dispatch = %+v", got)
	}
	// Without a known directory the review says it opens here.
	m = openFixture(t, f, detailLocation{owner: owner, task: f.value.ID})
	key(m, 's', 0)
	contains(t, visible(m), "Opens Claude here and returns on exit.")
}

// A harness's launch note shows, sanitized, in its panel and its launch
// review, and follows h; the other harness shows none.
func TestLaunchNoteFollowsTheHarness(t *testing.T) {
	f := newInteractionFixture(t)
	f.value.Phase = tracking.PhaseBacklog
	m := openFixture(t, f, detailLocation{owner: owner, task: f.value.ID})
	m.SetLaunchNote(func(h Harness) string {
		if h == Codex {
			return "Codex keeps its agents key.\x1b[31m"
		}
		return ""
	})
	absent := func() {
		t.Helper()
		if strings.Contains(visible(m), "keeps its agents key") {
			t.Fatalf("note shown for Claude: %q", visible(m))
		}
	}
	absent()
	key(m, 'h', 0)
	contains(t, visible(m), "Codex keeps its agents key. [31m")
	assertOnlyStyles(t, m.View().Content)
	key(m, 's', 0)
	contains(t, visible(m), "Run shipit-investigate in Codex")
	contains(t, visible(m), "Codex keeps its agents key. [31m")
	key(m, 'h', 0)
	contains(t, visible(m), "Run shipit-investigate in Claude")
	absent()
	key(m, 'h', 0)
	contains(t, visible(m), "Codex keeps its agents key. [31m")
	// A blocked harness shows its reason instead.
	m = openFixture(t, f, detailLocation{owner: owner, task: f.value.ID})
	m.SetLaunchNote(func(Harness) string { return "Codex keeps its agents key." })
	blockClaude(t, m, "Claude is not on PATH.")
	contains(t, visible(m), "Claude is not on PATH.")
	absent()
}

// The configured launch settings show, sanitized, in the panel and the
// launch and resume reviews for the harness and the task's phase, and
// follow h; a harness without settings shows none.
func TestLaunchProfileShowsInThePanelAndReviews(t *testing.T) {
	f := newInteractionFixture(t)
	f.value.Phase = tracking.PhaseBuild
	m, _ := talking(t, f, taskTalks(), nil)
	var asked []tracking.Phase
	m.SetLaunchProfile(func(id project.ID, h Harness, phase tracking.Phase) string {
		if id != owner {
			t.Fatalf("profile for %s", id)
		}
		asked = append(asked, phase)
		if h == Claude {
			return "opus · effort high · plan mode · +2 dirs\x1b[31m"
		}
		return ""
	})
	const line = "Claude · opus · effort high · plan mode · +2 dirs [31m"
	rows := detailScreen(m)
	equal(t, rows[2], "│ "+line+strings.Repeat(" ", 63-ansi.StringWidth(line))+"│")
	assertOnlyStyles(t, m.View().Content)
	key(m, 'c', 0)
	enterText(m, "Why?")
	key(m, tea.KeyEnter, 0)
	contains(t, visible(m), line)
	key(m, 'h', 0)
	contains(t, visible(m), "Custom prompt to Codex")
	if strings.Contains(visible(m), "plan mode") {
		t.Fatalf("Codex shows Claude's settings: %q", visible(m))
	}
	key(m, tea.KeyEscape, 0)
	// The Codex panel has no settings line.
	if strings.Contains(visible(m), "plan mode") {
		t.Fatalf("Codex panel shows Claude's settings: %q", visible(m))
	}
	// A resume names the settings of the conversation's harness.
	drain(m, m.showTab(m.detail(), talks))
	key(m, tea.KeyEnter, 0)
	contains(t, visible(m), "Resume Claude conversation")
	contains(t, visible(m), line)
	quits(t, key(m, tea.KeyEnter, 0))
	if got := m.Reopen(); got.Phase != tracking.PhaseBuild || got.Conversation.ID != claudeTalk {
		t.Fatalf("reopen %+v", got)
	}
	for _, phase := range asked {
		if phase != tracking.PhaseBuild {
			t.Fatalf("asked for the profile of %s", phase)
		}
	}
}

// The dispatch panel is the featured block of the task details: pinned
// above the tabs on every task tab and while the Summary scrolls and folds.
func TestDispatchPanelIsPinnedAboveEveryTaskTab(t *testing.T) {
	f := newInteractionFixture(t)
	f.value.Phase = tracking.PhaseBacklog
	var b strings.Builder
	for range 60 {
		b.WriteString("- line\n")
	}
	f.value.Description = b.String()
	f.monitor = tracking.TADView{TaskID: f.value.ID, TaskRevision: f.value.Revision}
	m := openFixture(t, f, detailLocation{owner: owner, task: f.value.ID})
	top := detailScreen(m)[:6]
	equal(t, top[1], "╭─ Dispatch → Claude "+strings.Repeat("─", 44)+"╮")
	equal(t, top[2], "│ [s]  Run skill  shipit-investigate"+strings.Repeat(" ", 29)+"│")
	for _, keys := range [][]rune{{tea.KeyPgDown, tea.KeyPgDown}, {'-'}, {'+'}, {tea.KeyDown, ' '}} {
		for _, k := range keys {
			if k == ' ' {
				space(m)
				continue
			}
			key(m, k, 0)
		}
		rows := detailScreen(m)
		equal(t, strings.Join(rows[:6], "\n"), strings.Join(top, "\n"))
		equal(t, len(rows), 24)
	}
	for range len(detailTabs) - 1 {
		apply(m, key(m, tea.KeyTab, 0))
		fixedClock(m)
		rows := detailScreen(m)
		equal(t, rows[1], top[1])
		equal(t, strings.HasPrefix(rows[23], "s run skill  c prompt  ? keys"), true)
	}
	// A review replaces the panel; cancelling restores it.
	key(m, 'c', 0)
	if strings.Contains(visible(m), "╭─ Dispatch") {
		t.Fatal("the panel stayed over the review")
	}
	key(m, tea.KeyEscape, 0)
	contains(t, visible(m), "╭─ Dispatch → Claude")
}

func TestDispatchPanelFitsNarrowAndShortTerminals(t *testing.T) {
	f := newInteractionFixture(t)
	m := openFixture(t, f, detailLocation{owner: owner, task: f.value.ID})
	// A narrow terminal still frames each key on its own line.
	_, _ = m.Update(tea.WindowSizeMsg{Width: 40, Height: 24})
	rows := detailScreen(m)
	equal(t, rows[1], "╭─ Dispatch → Claude "+strings.Repeat("─", 18)+"╮")
	equal(t, rows[2], "│ [s]  Run skill  shipit-shape         │")
	equal(t, rows[5], "╰"+strings.Repeat("─", 38)+"╯")
	for _, row := range rows {
		if ansi.StringWidth(row) > 40 {
			t.Fatalf("row wider than the terminal: %q", row)
		}
	}
	// The reason wraps inside the frame and a long title is cut to it.
	blockClaude(t, m, "This project has no registered repository. Run shipit init in its Git worktree.")
	rows = detailScreen(m)
	equal(t, rows[1], "╭─ Dispatch → Claude · unavailable ────╮")
	equal(t, rows[2], "│ This project has no registered       │")
	equal(t, rows[3], "│ repository. Run shipit init in its   │")
	equal(t, rows[4], "│ Git worktree.                        │")
	_, _ = m.Update(tea.WindowSizeMsg{Width: 32, Height: 24})
	rows = detailScreen(m)
	equal(t, rows[1], "╭─ Dispatch → Claude · unava… ─╮")
	equal(t, ansi.StringWidth(rows[1]), 32)
	m.SetDispatchCheck(nil)

	// Below the framing width or height, one row keeps every key.
	for _, size := range []tea.WindowSizeMsg{{Width: 31, Height: 24}, {Width: 120, Height: 17}} {
		_, _ = m.Update(size)
		rows = detailScreen(m)
		equal(t, rows[1], ansi.Truncate("▌Dispatch → Claude   [s] Run shipit-shape   [c] Custom prompt   [h] Switch to Codex", size.Width, ""))
		equal(t, strings.TrimSpace(rows[2]), "Summary   Comments   Artifacts   Decisions   Monitoring   Native   Conversations"[:min(size.Width-1, 80)])
		equal(t, len(rows), size.Height)
	}
	// The one row says why when this terminal cannot dispatch.
	blockClaude(t, m, "No registered repository.")
	rows = detailScreen(m)
	equal(t, rows[1], "▌Dispatch → Claude   ✕ No registered repository.   [h] Switch to Codex")
	contains(t, m.View().Content, paint("✕ No registered repository.", sgrYellow))
}

// Dispatch that cannot work from this terminal says so up front and s and
// c explain instead of opening a review.
func TestUnavailableDispatchDisablesSkillAndPrompt(t *testing.T) {
	f := newInteractionFixture(t)
	f.value.Phase = tracking.PhaseBacklog
	m := openFixture(t, f, detailLocation{owner: owner, task: f.value.ID})
	reason := "Claude is not on PATH. Install it or add it to PATH, or press h to switch."
	asked := blockClaude(t, m, reason)
	rows := detailScreen(m)
	equal(t, rows[1], "╭─ Dispatch → Claude · unavailable "+strings.Repeat("─", 30)+"╮")
	equal(t, rows[2], "│ Claude is not on PATH. Install it or add it to PATH, or press  │")
	equal(t, rows[3], "│ h to switch.                                                   │")
	equal(t, rows[4], "│ [s]  Run skill  shipit-investigate"+strings.Repeat(" ", 29)+"│")
	equal(t, rows[5], "│ [c]  Send a custom prompt"+strings.Repeat(" ", 38)+"│")
	equal(t, rows[6], "│ [h]  Switch to Codex"+strings.Repeat(" ", 43)+"│")
	view := m.View().Content
	contains(t, view, paint("Claude is not on PATH. Install it or add it to PATH, or press", sgrYellow))
	contains(t, view, paint("[s]", sgrFaint)+"  "+paint("Run skill  ", sgrFaint)+paint("shipit-investigate", sgrBold))
	contains(t, view, paint("[c]", sgrFaint)+"  "+paint("Send a custom prompt", sgrFaint))
	contains(t, view, paint("[h]", sgrBold, sgrCyan)+"  Switch to Codex")
	assertOnlyStyles(t, view)
	// Check text is sanitized like any other untrusted text.
	blockClaude(t, m, "Bad\x1b]8;;x\x07 reason")
	contains(t, visible(m), "│ Bad ]8;;x  reason")
	assertOnlyStyles(t, m.View().Content)
	asked = blockClaude(t, m, reason)

	for _, k := range []rune{'s', 'c'} {
		key(m, k, 0)
		if m.detail().confirmation != nil {
			t.Fatalf("%c opened a review that cannot launch", k)
		}
		contains(t, visible(m), "Claude is not on PATH. Install it or add it to PATH, or press h to switch.")
	}
	if (*asked)[len(*asked)-1] != Claude {
		t.Fatalf("checked %v", *asked)
	}
	// Another harness that can open here enables both again.
	key(m, 'h', 0)
	contains(t, visible(m), "╭─ Dispatch → Codex ─")
	key(m, 's', 0)
	contains(t, visible(m), "Run shipit-investigate in Codex")

	// The Run row says why instead of listing keys that would not work.
	m = dispatchBoard(t, f, 1, nil)
	blockClaude(t, m, "No registered repository. Run shipit init.")
	styled, plain := screen(t, m)
	equal(t, plain[22], "Run       ✕ No registered repository. Run shipit init.   h switch to Codex")
	contains(t, styled[22], paint("✕ No registered repository. Run shipit init.", sgrYellow))
	// A board key opens the task and explains rather than reviewing.
	apply(m, key(m, 'c', 0))
	if m.detail().confirmation != nil {
		t.Fatal("a blocked board dispatch opened a review")
	}
	contains(t, visible(m), "No registered repository. Run shipit init.")
	if m.Dispatch().TaskID != "" || len(f.writes) != 0 {
		t.Fatal("a blocked dispatch launched or recorded")
	}
}

// The a menu is named for workflow decisions so it is not mistaken for
// dispatch.
func TestWorkflowActionsMenuIsNotDispatch(t *testing.T) {
	f := newInteractionFixture(t)
	f.value.Phase, f.value.Status = tracking.PhaseBuild, tracking.StatusFailed
	m := openFixture(t, f, detailLocation{owner: owner, task: f.value.ID})
	contains(t, detailScreen(m)[23], "a workflow actions")
	key(m, 'a', 0)
	contains(t, visible(m), "Workflow actions")
	if strings.Contains(visible(m), "More actions") || strings.Contains(visible(m), "Custom prompt") {
		t.Fatalf("workflow menu mixes in dispatch: %q", visible(m))
	}
	key(m, '?', 0)
	contains(t, visible(m), "Keys · Workflow actions")
}

// A phase skill the harness does not have installed is still offered: the
// panel says it is sent inline and how to install it, and the launch sends
// its full bundled text.
func TestUninstalledPhaseSkillIsSentInline(t *testing.T) {
	f := newInteractionFixture(t)
	m := openFixture(t, f, detailLocation{owner: owner, task: f.value.ID})
	var asked []string
	m.SetSkillInstalled(func(h Harness, skill string) bool {
		asked = append(asked, string(h)+" "+skill)
		return h == Codex
	})
	run := "[s]  Run skill  shipit-shape (sent inline)"
	hint := "Not installed in Claude, so Shipit sends its full text; run"
	rows := detailScreen(m)
	equal(t, rows[1], "╭─ Dispatch → Claude "+strings.Repeat("─", 44)+"╮")
	equal(t, rows[2], "│ "+run+strings.Repeat(" ", 62-ansi.StringWidth(run))+" │")
	equal(t, rows[3], "│ "+hint+strings.Repeat(" ", 62-ansi.StringWidth(hint))+" │")
	equal(t, rows[4], "│ shipit skills sync to install."+strings.Repeat(" ", 32)+" │")
	equal(t, rows[5], "│ [c]  Send a custom prompt"+strings.Repeat(" ", 38)+"│")
	view := m.View().Content
	contains(t, view, paint("[s]", sgrBold, sgrCyan)+"  Run skill  "+paint("shipit-shape", sgrBold)+" (sent inline)")
	contains(t, view, paint(hint, sgrFaint))
	assertOnlyStyles(t, view)
	if asked[len(asked)-1] != "claude shipit-shape" {
		t.Fatalf("checked %v", asked)
	}

	key(m, 's', 0)
	review := visible(m)
	contains(t, review, "Run shipit-shape in Claude (sent inline)")
	contains(t, review, "Not installed in Claude, so Shipit sends its full text; run")
	if cmd := key(m, tea.KeyEnter, 0); cmd == nil {
		t.Fatal("an inline skill did not launch")
	}
	_, body, err := skills.Instructions("shipit-shape")
	if err != nil {
		t.Fatal(err)
	}
	brief := "Shipit task task-1 in project " + string(owner) + " (shaping, revision 4): " + f.value.Title
	got := m.Dispatch()
	equal(t, got.Inline, true)
	equal(t, got.Prompt, "Shipit sent the shipit-shape skill inline because it is not installed in Claude. "+
		"Follow its instructions for the Shipit task named after them.\n\n<shipit-skill name=\"shipit-shape\">\n"+
		"Description: Help the user lead shaping for a Shipit task in its existing native session. Refine scope, implementation approach, and checkable acceptance criteria.\n\n"+
		body+"\n</shipit-skill>\n\n"+brief)
	m.ReturnFromNative(nil, "")
	apply(m, m.Init()().(tea.BatchMsg)[0])

	// The narrow row marks the skill inline.
	_, _ = m.Update(tea.WindowSizeMsg{Width: 140, Height: 17})
	equal(t, detailScreen(m)[1], "▌Dispatch → Claude   [s] Run shipit-shape (inline)   [c] Custom prompt   [h] Switch to Codex")
	_, _ = m.Update(tea.WindowSizeMsg{Width: 120, Height: 24})

	// A harness with the current skill installed runs it by name, and the
	// review follows a switch either way.
	key(m, 'h', 0)
	contains(t, strings.Join(detailScreen(m)[:4], "\n"), "Run skill  shipit-shape (installed in Codex)")
	key(m, 's', 0)
	contains(t, visible(m), "Run shipit-shape in Codex")
	key(m, 'h', 0)
	contains(t, visible(m), "Run shipit-shape in Claude (sent inline")
	key(m, 'h', 0)
	if strings.Contains(visible(m), "sent inline") {
		t.Fatal("switching to an installed skill kept it inline")
	}
	key(m, tea.KeyEnter, 0)
	if got := m.Dispatch(); got.Inline || !strings.HasPrefix(got.Prompt, "$shipit-shape Shipit task task-1") {
		t.Fatalf("installed dispatch %+v", got)
	}
	m.ReturnFromNative(nil, "")
	apply(m, m.Init()().(tea.BatchMsg)[0])

	// A blocked terminal reports only its reason; the skill line is faint.
	blockClaude(t, m, "This project has no registered repository. Run shipit init in its Git worktree.")
	key(m, 'h', 0)
	panel := strings.Join(detailScreen(m)[:8], "\n")
	if !strings.Contains(panel, "unavailable") || strings.Contains(panel, "Not installed") {
		t.Fatal("a blocked dispatch also explained the inline skill")
	}
	contains(t, m.View().Content, paint(" (sent inline)", sgrFaint))

	// The Run row previews the inline skill too.
	m = dispatchBoard(t, f, 1, nil)
	m.SetSkillInstalled(func(Harness, string) bool { return false })
	styled, plain := screen(t, m)
	equal(t, plain[22], "Run        s  shipit-investigate in Claude (inline)   c custom prompt   h switch to Codex")
	contains(t, styled[22], paint(" in Claude", sgrFaint)+paint(" (inline)", sgrFaint))
}

// The inline prompt is one argument within the cap; a skill that cannot
// be sent closes the review and explains instead of launching.
func TestInlineSkillPromptIsBounded(t *testing.T) {
	f := newInteractionFixture(t)
	m := openFixture(t, f, detailLocation{owner: owner, task: f.value.ID})
	m.SetSkillInstalled(func(Harness, string) bool { return false })
	for _, tc := range []struct {
		body string
		err  error
		ok   bool
	}{
		{"", errors.New("bundle unreadable"), false},
		{strings.Repeat("x", maxPrompt), nil, false},
		{strings.Repeat("x", maxPrompt-1000), nil, true},
	} {
		m.bundled = func(string) (string, string, error) { return "Describe.", tc.body, tc.err }
		key(m, 's', 0)
		cmd := key(m, tea.KeyEnter, 0)
		got := m.Dispatch()
		if tc.ok {
			if cmd == nil || len(got.Prompt) > maxPrompt || strings.HasPrefix(got.Prompt, "-") {
				t.Fatalf("bounded prompt of %d bytes", len(got.Prompt))
			}
			continue
		}
		if cmd != nil || got.TaskID != "" || m.detail().confirmation != nil {
			t.Fatalf("an unsendable skill launched: %d bytes", len(got.Prompt))
		}
		contains(t, visible(m), "shipit-shape cannot be sent inline. Run shipit skills sync to install it, or press c")
	}
}
