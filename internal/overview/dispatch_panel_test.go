package overview

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/tracking"
)

// blockClaude is a dispatch check under which only Codex can open here.
func blockClaude(t *testing.T, m *Model, reason string) *[]Harness {
	t.Helper()
	var asked []Harness
	m.SetDispatchCheck(func(id project.ID, h Harness) string {
		if id != owner {
			t.Fatalf("dispatch checked for %s", id)
		}
		asked = append(asked, h)
		if h == Claude {
			return reason
		}
		return ""
	})
	return &asked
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
	blockClaude(t, m, "Start shipit from this project's Git worktree to dispatch.")
	rows = detailScreen(m)
	equal(t, rows[1], "╭─ Dispatch → Claude · unavailable ────╮")
	equal(t, rows[2], "│ Start shipit from this project's Git │")
	equal(t, rows[3], "│ worktree to dispatch.                │")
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
		equal(t, strings.TrimSpace(rows[2]), "Summary   Comments   Artifacts   Decisions   Monitoring   Native"[:min(size.Width-1, 64)])
		equal(t, len(rows), size.Height)
	}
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

	// The board row says why instead of listing keys that would not work.
	m = dispatchBoard(t, f, 1, nil)
	blockClaude(t, m, "Start shipit from this project's Git worktree to dispatch.")
	styled, plain := screen(t, m)
	equal(t, plain[22], "▌Dispatch → Claude   ✕ Start shipit from this project's Git worktree to dispatch.   [h] Switch to Codex")
	contains(t, styled[22], paint("✕ Start shipit from this project's Git worktree to dispatch.", sgrYellow))
	// A board key opens the task and explains rather than reviewing.
	apply(m, key(m, 'c', 0))
	if m.detail().confirmation != nil {
		t.Fatal("a blocked board dispatch opened a review")
	}
	contains(t, visible(m), "Start shipit from this project's Git worktree to dispatch.")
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

// A phase skill missing from the harness's personal skills says so and
// blocks s; a custom prompt still opens its review.
func TestMissingPhaseSkillBlocksOnlySkillDispatch(t *testing.T) {
	f := newInteractionFixture(t)
	m := openFixture(t, f, detailLocation{owner: owner, task: f.value.ID})
	var asked []string
	m.SetSkillInstalled(func(h Harness, skill string) bool {
		asked = append(asked, string(h)+" "+skill)
		return h == Codex
	})
	missing := "shipit-shape is not installed for Claude — run shipit init"
	rows := detailScreen(m)
	equal(t, rows[1], "╭─ Dispatch → Claude "+strings.Repeat("─", 44)+"╮")
	equal(t, rows[2], "│ "+missing+strings.Repeat(" ", 64-2-ansi.StringWidth(missing))+" │")
	equal(t, rows[3], "│ [s]  Run skill  shipit-shape"+strings.Repeat(" ", 35)+"│")
	equal(t, rows[4], "│ [c]  Send a custom prompt"+strings.Repeat(" ", 38)+"│")
	view := m.View().Content
	contains(t, view, paint(missing, sgrYellow))
	contains(t, view, paint("[s]", sgrFaint)+"  "+paint("Run skill  ", sgrFaint)+paint("shipit-shape", sgrBold))
	contains(t, view, paint("[c]", sgrBold, sgrCyan)+"  Send a custom prompt")
	assertOnlyStyles(t, view)
	if asked[len(asked)-1] != "claude shipit-shape" {
		t.Fatalf("checked %v", asked)
	}

	key(m, 's', 0)
	if m.detail().confirmation != nil {
		t.Fatal("s opened a review for a missing skill")
	}
	contains(t, visible(m), missing+". Press c for a custom prompt.")
	key(m, 'c', 0)
	contains(t, visible(m), "Custom prompt to Claude")
	key(m, tea.KeyEscape, 0)

	// The narrow row says the same in place of s.
	_, _ = m.Update(tea.WindowSizeMsg{Width: 140, Height: 17})
	equal(t, detailScreen(m)[1], "▌Dispatch → Claude   ✕ "+missing+"   [c] Custom prompt   [h] Switch to Codex")
	_, _ = m.Update(tea.WindowSizeMsg{Width: 120, Height: 24})

	// A harness with the skill installed runs it.
	key(m, 'h', 0)
	key(m, 's', 0)
	contains(t, visible(m), "Run shipit-shape in Codex")
	key(m, tea.KeyEscape, 0)

	// A blocked terminal reports only its reason, not the skill.
	blockClaude(t, m, "Start shipit from this project's Git worktree to dispatch.")
	key(m, 'h', 0)
	if panel := strings.Join(detailScreen(m)[:8], "\n"); !strings.Contains(panel, "unavailable") || strings.Contains(panel, missing) {
		t.Fatal("a blocked dispatch also reported the missing skill")
	}

	// The board row previews the missing skill too.
	m = dispatchBoard(t, f, 1, nil)
	m.SetSkillInstalled(func(Harness, string) bool { return false })
	_, plain := screen(t, m)
	contains(t, plain[22], "✕ shipit-investigate is not installed for Claude — run shipit init   [c] Custom prompt")
}
