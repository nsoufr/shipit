package overview

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/tracking"
)

// dispatchBoard is a loaded board on the given tab (1 is Backlog) whose only
// card is the interaction fixture's task.
func dispatchBoard(t *testing.T, f *interactionFixture, tab int, roles map[string]Harness) *Model {
	t.Helper()
	m := New(t.Context(), f, owner, false)
	m.SetRoles(func(id project.ID) map[string]Harness {
		if id != owner {
			t.Fatalf("roles read for %s", id)
		}
		return roles
	})
	_, _ = m.Update(tea.WindowSizeMsg{Width: 120, Height: 24})
	m.selection.phase = tab
	m.save(loaded{location: m.selection, board: tracking.OverviewSnapshot{
		OverviewRequest: tracking.OverviewRequest{ProjectID: owner}, Name: "Fixture project", At: boardAt,
		Cards: []tracking.OverviewCard{{TaskID: f.value.ID, Revision: f.value.Revision, Title: f.value.Title, Status: f.value.Status}},
	}})
	return m
}

func TestBoardFeaturesPhaseActionsForTheSelectedCard(t *testing.T) {
	f := newInteractionFixture(t)
	m := dispatchBoard(t, f, 1, map[string]Harness{"investigate": Codex, "build": Claude})
	styled, plain := screen(t, m)
	// The Run row sits in the strip, above the Keys row: the phase skill's
	// key on the accent block with the skill and its harness, then the
	// custom prompt and the other harness as bold keys with dim labels. No
	// key appears on both rows.
	equal(t, plain[22], "Run        s  shipit-investigate in Codex   c custom prompt   h switch to Claude")
	equal(t, styled[22], paint("Run       ", sgrFaint)+paint(" s ", sgrReverse, sgrMagenta, sgrBold)+" "+
		paint("shipit-investigate", sgrBold)+paint(" in Codex", sgrFaint)+"   "+paint("c", sgrBold)+" "+paint("custom prompt", sgrFaint)+
		"   "+paint("h", sgrBold)+" "+paint("switch to Claude", sgrFaint))
	equal(t, plain[23], boardKeys("open task"))
	equal(t, plain[21], "Task      task-1 · Backlog · Waiting for user · rev 4")

	// h switches the harness of this phase only; the configured role stays
	// the default of every other phase.
	key(m, 'h', 0)
	_, plain = screen(t, m)
	equal(t, plain[22], "Run        s  shipit-investigate in Claude   c custom prompt   h switch to Codex")
	key(m, 'h', 0)
	_, plain = screen(t, m)
	contains(t, plain[22], "shipit-investigate in Codex")

	// Shaping has no configured role and defaults to Claude.
	m = dispatchBoard(t, f, 2, nil)
	_, plain = screen(t, m)
	equal(t, plain[22], "Run        s  shipit-shape in Claude   c custom prompt   h switch to Codex")
	// Build and QA skills act only in a running daemon run.
	for tab, skill := range map[int]string{3: "shipit-delegate", 4: "shipit-qa"} {
		m = dispatchBoard(t, f, tab, map[string]Harness{"build": Claude})
		_, plain = screen(t, m)
		equal(t, plain[22], "Run       c custom prompt   h switch to Codex")
		f.value.Status = tracking.StatusRunning
		m = dispatchBoard(t, f, tab, map[string]Harness{"build": Claude})
		_, plain = screen(t, m)
		contains(t, plain[22], " s  "+skill+" in Claude")
		f.value.Status = tracking.StatusWaitingForUser
	}
	// Ship and TAD have no phase skill; the custom prompt stays available.
	for _, tab := range []int{5, 6} {
		m = dispatchBoard(t, f, tab, nil)
		_, plain = screen(t, m)
		equal(t, plain[22], "Run       c custom prompt   h switch to Codex")
		equal(t, plain[23], boardKeys("open task"))
	}
	// Without a selected card there is no Run row.
	m = dispatchBoard(t, f, 1, nil)
	m.choose(boardCard{})
	_, plain = screen(t, m)
	equal(t, plain[21], "Task      No card selected")
	equal(t, plain[22], "")
	equal(t, plain[23], boardKeys("open task"))
	key(m, 'h', 0)
	if cmd := key(m, 's', 0); cmd != nil || len(m.harnesses) != 0 || len(m.details) != 0 {
		t.Fatal("a dispatch key acted without a selected card")
	}
}

func TestPhaseSkillDispatchUsesTheCanonicalTask(t *testing.T) {
	for _, c := range []struct {
		phase  tracking.Phase
		roles  map[string]Harness
		prompt string
		name   string
	}{
		{tracking.PhaseBacklog, map[string]Harness{"investigate": Codex}, "$shipit-investigate ", "Codex"},
		{tracking.PhaseShaping, nil, "/shipit-shape ", "Claude"},
		{tracking.PhaseBuild, map[string]Harness{"build": Codex}, "$shipit-delegate ", "Codex"},
		{tracking.PhaseQA, map[string]Harness{"qa": Claude}, "/shipit-qa ", "Claude"},
	} {
		t.Run(string(c.phase), func(t *testing.T) {
			f := newInteractionFixture(t)
			f.value.Phase, f.value.Title = c.phase, "Fix \x1b[31mlogin\nflow"
			if c.phase == tracking.PhaseBuild || c.phase == tracking.PhaseQA {
				f.value.Status = tracking.StatusRunning
			}
			// The board shows the Overview tab; the canonical phase decides.
			m := dispatchBoard(t, f, 0, c.roles)
			m.choose(boardCard{OverviewCard: tracking.OverviewCard{TaskID: f.value.ID}, phase: tracking.PhaseShip})
			cmd := key(m, 's', 0)
			if cmd == nil {
				t.Fatal("s did not read the canonical task")
			}
			apply(m, cmd)
			view := visible(m)
			skill := strings.TrimSpace(c.prompt[1:])
			contains(t, view, "Run "+skill+" in "+c.name)
			contains(t, view, "Task task-1 · revision 4 · "+string(c.phase))
			contains(t, view, "records nothing")
			if m.Dispatch().TaskID != "" {
				t.Fatal("reviewing a dispatch launched it")
			}
			if cmd := key(m, tea.KeyEnter, 0); cmd == nil {
				t.Fatal("confirming a dispatch did not leave the overview")
			}
			want := Dispatch{ProjectID: owner, TaskID: f.value.ID, Harness: Harness(strings.ToLower(c.name)), Skill: skill,
				Prompt: c.prompt + "Shipit task task-1 in project " + string(owner) + " (" + string(c.phase) + ", revision 4): Fix  [31mlogin flow", Phase: c.phase}
			if got := m.Dispatch(); got != want {
				t.Fatalf("dispatch\n got %+v\nwant %+v", got, want)
			}
			if len(f.writes) != 0 {
				t.Fatalf("dispatch recorded workflow writes: %+v", f.writes)
			}
			m.ReturnFromNative(nil, "")
			contains(t, visible(m), c.name+" session ended")
			if m.Dispatch().TaskID != "" {
				t.Fatal("return would replay the dispatch")
			}
		})
	}
}

func TestPhaseSkillNeedsAnEligibleCanonicalTask(t *testing.T) {
	f := newInteractionFixture(t)
	f.value.Phase = tracking.PhaseShip
	m := New(t.Context(), f, owner, false)
	apply(m, m.openDetail(detailLocation{owner: owner, task: f.value.ID}))
	// The dispatch panel offers only c and h, with a short note.
	rows := detailScreen(m)
	equal(t, rows[1], "╭─ Dispatch → Claude "+strings.Repeat("─", 44)+"╮")
	equal(t, rows[2], "│ [c]  Send a custom prompt"+strings.Repeat(" ", 38)+"│")
	equal(t, rows[3], "│ [h]  Switch to Codex"+strings.Repeat(" ", 43)+"│")
	equal(t, rows[4], "│ Ship has no phase skill."+strings.Repeat(" ", 39)+"│")
	contains(t, m.View().Content, paint("Ship has no phase skill.", sgrFaint))
	equal(t, rows[23], "c prompt  ? keys  tab view  ↑↓ section  space fold  a workflow actions  esc back")
	key(m, 's', 0)
	if m.detail().confirmation != nil {
		t.Fatal("a Ship task offered a phase skill")
	}
	contains(t, visible(m), "Ship has no phase skill. Press c for a custom prompt.")
	// h in details switches the harness of the canonical phase.
	key(m, 'h', 0)
	contains(t, visible(m), "╭─ Dispatch → Codex ")
	contains(t, visible(m), "│ [h]  Switch to Claude ")
	if m.harnesses[tracking.PhaseShip] != Codex {
		t.Fatalf("h chose %+v", m.harnesses)
	}
	f.value.Phase = "unknown"
	apply(m, key(m, 'r', 0))
	key(m, 's', 0)
	contains(t, visible(m), "unknown has no phase skill.")
	f.value.Phase = tracking.PhaseShip

	f.value.Phase, f.value.ExternalReview = tracking.PhaseQA, true
	apply(m, key(m, 'r', 0))
	if strings.Contains(visible(m), "[s]") || strings.Contains(visible(m), "s run skill") {
		t.Fatal("an external review offered a phase skill")
	}
	key(m, 's', 0)
	contains(t, visible(m), "External reviews have no phase skill")

	f.value.ExternalReview, f.value.Stopped = false, true
	apply(m, key(m, 'r', 0))
	key(m, 's', 0)
	contains(t, visible(m), "Stopped tasks have no phase skill")

	// A board key on a task that fails to load opens nothing.
	f.value.Stopped, f.err = false, tracking.ErrNotFound
	m = dispatchBoard(t, f, 1, nil)
	apply(m, key(m, 's', 0))
	if m.detail().confirmation != nil {
		t.Fatal("dispatch review opened without a canonical task")
	}
	// Dispatch keys wait for the canonical task.
	f.err = nil
	m = New(t.Context(), f, owner, false)
	m.openDetail(detailLocation{owner: owner, task: f.value.ID})
	key(m, 's', 0)
	key(m, 'c', 0)
	key(m, 'h', 0)
	if m.detail().confirmation != nil || len(m.harnesses) != 0 {
		t.Fatal("dispatch keys acted before the task loaded")
	}
	// The inbox has no task to dispatch.
	m = New(t.Context(), f, owner, false)
	apply(m, m.openDetail(detailLocation{owner: owner, panel: inbox}))
	key(m, 'c', 0)
	if m.detail().confirmation != nil || strings.Contains(visible(m), "Custom prompt") {
		t.Fatal("the inbox offered a dispatch")
	}
}

func TestCustomPromptInputCancelAndSubmit(t *testing.T) {
	f := newInteractionFixture(t)
	m := dispatchBoard(t, f, 2, map[string]Harness{"investigate": Codex})
	apply(m, key(m, 'c', 0))
	view := visible(m)
	contains(t, view, "Custom prompt to Claude")
	contains(t, view, "Prompt for Claude")
	// Shortcut letters are prompt text while the input has focus.
	enterText(m, "hs?")
	if len(m.harnesses) != 0 || !m.typing() {
		t.Fatal("prompt text was read as shortcuts")
	}
	key(m, tea.KeyEscape, 0)
	if m.detail().confirmation != nil || m.Dispatch().TaskID != "" {
		t.Fatal("Esc did not cancel the prompt")
	}

	key(m, 'c', 0)
	key(m, tea.KeyEnter, 0)
	contains(t, visible(m), "Enter a prompt to send")
	enterText(m, "Explain the failure")
	key(m, 'j', tea.ModCtrl)
	enterText(m, "then plan a fix")
	key(m, tea.KeyEnter, 0)
	view = visible(m)
	contains(t, view, "Explain the failure")
	contains(t, view, "⏎ launch")
	// In review, h switches the harness of the prompt before launch.
	key(m, 'h', 0)
	contains(t, visible(m), "Custom prompt to Codex")
	key(m, 'x', 0)
	if m.Dispatch().TaskID != "" {
		t.Fatal("an unrelated key launched the prompt")
	}
	_ = key(m, 'y', 0)
	want := Dispatch{ProjectID: owner, TaskID: f.value.ID, Harness: Codex,
		Prompt: "Shipit task task-1 in project " + string(owner) + " (shaping, revision 4): Original task\n\nExplain the failure\nthen plan a fix", Phase: tracking.PhaseShaping}
	if got := m.Dispatch(); got != want {
		t.Fatalf("dispatch\n got %+v\nwant %+v", got, want)
	}
	if len(f.writes) != 0 {
		t.Fatalf("custom prompt recorded workflow writes: %+v", f.writes)
	}
	m.ReturnFromNative(nil, "Codex exited with status 2.")
	contains(t, visible(m), "Codex exited with status 2.")
	apply(m, m.Init()().(tea.BatchMsg)[0])

	// A long prompt keeps its first 4,000 bytes.
	key(m, 'c', 0)
	enterText(m, strings.Repeat("é", 2100))
	if got := len(m.detail().confirmation.text); got != 4000 {
		t.Fatalf("prompt kept %d bytes", got)
	}
}

func TestDispatchHelpListsThePrimaryActions(t *testing.T) {
	f := newInteractionFixture(t)
	m := dispatchBoard(t, f, 1, nil)
	key(m, '?', 0)
	view := visible(m)
	contains(t, view, "Run the phase skill in the harness")
	contains(t, view, "Send a custom prompt")
	contains(t, view, "Switch between Claude and Codex")
	key(m, '?', 0)
	apply(m, key(m, tea.KeyEnter, 0))
	key(m, '?', 0)
	contains(t, visible(m), "Run the phase skill in the harness")
	key(m, '?', 0)
	key(m, 's', 0)
	key(m, '?', 0)
	contains(t, visible(m), "Keys · Launch")
	contains(t, visible(m), "Open the harness with this request")
}
