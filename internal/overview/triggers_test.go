package overview

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/contribyard/shipit/internal/daemon"
	"github.com/contribyard/shipit/internal/flow"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/tracking"
)

// triggerCall is one manual trigger the overview sent.
type triggerCall struct {
	method   string
	owner    project.ID
	phase    string
	task     tracking.TaskID
	revision uint64
	actor    string
}

// triggerClient is the daemon client with the Task 67 triggers and the
// autopilot toggle recorded.
type triggerClient struct {
	*interactionFixture
	calls    []triggerCall
	err      error
	run      daemon.PhaseRunReceipt
	watchers daemon.WatcherRunReceipt
	state    tracking.AutopilotState
}

func (c *triggerClient) TriggerRun(_ context.Context, id project.ID, phase string, task tracking.TaskID, revision uint64, actor string) (daemon.PhaseRunReceipt, error) {
	c.calls = append(c.calls, triggerCall{"run", id, phase, task, revision, actor})
	return c.run, c.err
}

func (c *triggerClient) RestartPhaseScript(_ context.Context, id project.ID, phase, actor string) (daemon.ScriptRestartReceipt, error) {
	c.calls = append(c.calls, triggerCall{"script", id, phase, "", 0, actor})
	return daemon.ScriptRestartReceipt{Phase: tracking.Phase(phase), Stopped: true}, c.err
}

func (c *triggerClient) RunWatchersNow(_ context.Context, id project.ID, phase string, task tracking.TaskID, actor string) (daemon.WatcherRunReceipt, error) {
	c.calls = append(c.calls, triggerCall{"watchers", id, phase, task, 0, actor})
	return c.watchers, c.err
}

func (c *triggerClient) ToggleAutopilot(_ context.Context, id project.ID, phase string, revision uint64) (tracking.AutopilotState, error) {
	c.calls = append(c.calls, triggerCall{"toggle", id, phase, "", revision, ""})
	return c.state, c.err
}

const brokenID tracking.TaskID = "f1e2d3c4b5a6"

func triggerFlow() tracking.FlowView {
	view := tracking.FlowView{ProjectID: owner, Definition: flow.Default(),
		Autopilots: map[string]tracking.AutopilotState{"build": {Enabled: true, Revision: 2}}}
	build := &view.Definition.Phases[2]
	build.Skills = map[string]string{"delegate": "delegate/SKILL.md"}
	build.Autopilot = &flow.Autopilot{Skill: "delegate", Harness: "claude", Script: "./poll_reviews.sh"}
	build.Watchers = []flow.Watcher{{Script: "./ci_green", Interval: "1m"}}
	return view
}

func triggerSnapshot() tracking.OverviewSnapshot {
	return tracking.OverviewSnapshot{
		OverviewRequest: tracking.OverviewRequest{ProjectID: owner, Phase: tracking.PhaseBuild},
		Name:            "Fixture project", At: boardAt,
		PhaseCounts: map[tracking.Phase]int{tracking.PhaseBuild: 3},
		Cards: []tracking.OverviewCard{
			{TaskID: brokenID, Revision: 7, Title: "Broken build", Status: tracking.StatusFailed, FailedRuns: tracking.RunCount{Runs: 6, Limit: 6}},
			{TaskID: "busy-card-1", Revision: 2, Title: "Busy build", Status: tracking.StatusRunning},
			{TaskID: "queued-card", Revision: 1, Title: "Waiting build", Status: tracking.StatusQueued},
		},
	}
}

// triggerBoard opens the Build tab with the failed card selected.
func triggerBoard(t *testing.T, width int, p Palette) (*Model, *triggerClient) {
	t.Helper()
	c := &triggerClient{interactionFixture: newInteractionFixture(t), run: daemon.PhaseRunReceipt{RunID: "run_0123456789abcdef"},
		watchers: daemon.WatcherRunReceipt{Started: 1}, state: tracking.AutopilotState{Revision: 3}}
	m := New(t.Context(), c, owner, false)
	m.SetPalette(p)
	m.clock = func() time.Time { return boardAt }
	m.selection.phase = 3
	_, _ = m.Update(tea.WindowSizeMsg{Width: width, Height: 30})
	m.save(loaded{location: m.selection, board: triggerSnapshot(), flow: triggerFlow()})
	m.focus(stop{brokenID, tracking.PhaseBuild, tracking.StatusFailed})
	return m, c
}

func shiftR(m *Model) tea.Cmd { return key(m, 'R', tea.ModShift) }
func shiftA(m *Model) tea.Cmd { return key(m, 'A', tea.ModShift) }

func plainLines(t *testing.T, m *Model) []string {
	t.Helper()
	if len(m.details) != 0 {
		return detailScreen(m)
	}
	_, plain := screen(t, m)
	return plain
}

func hasLine(t *testing.T, m *Model, want string) {
	t.Helper()
	lines := plainLines(t, m)
	for _, line := range lines {
		if strings.TrimRight(line, " ") == want {
			return
		}
	}
	t.Fatalf("missing line %q in\n%s", want, strings.Join(lines, "\n"))
}

func lacks(t *testing.T, text, part string) {
	t.Helper()
	if strings.Contains(text, part) {
		t.Fatalf("unexpected %q in %q", part, text)
	}
}

// confirmTrigger presses y and applies the reply of the daemon request.
func confirmTrigger(t *testing.T, m *Model) {
	t.Helper()
	cmd := key(m, 'y', 0)
	if cmd == nil {
		t.Fatal("y did not submit the trigger")
	}
	feed(m, settle(cmd))
}

func TestCardMenuListsEveryTriggerAndCancels(t *testing.T) {
	m, c := triggerBoard(t, 120, PaletteANSI16)
	shiftR(m)
	for _, want := range []string{
		"Run for Broken build f1e2d3c4",
		"› [1] Run delegate now   daemon run · Claude",
		"  [2] Requeue in Build   waits for autopilot order",
		"  [3] Run watchers now   ./ci_green",
		"1–3 choose   esc cancel",
		"Keys      ⏎ choose   esc cancel   ? all keys",
	} {
		hasLine(t, m, want)
	}
	styled := m.View().Content
	contains(t, styled, paint("Run for Broken build", sgrBold)+paint(" f1e2d3c4", sgrFaint))
	contains(t, styled, m.tint("›", toneAccent)+" "+m.tint("[1]", toneAccent, sgrBold))
	contains(t, styled, paint("daemon run · Claude", sgrFaint))
	key(m, tea.KeyEscape, 0)
	lacks(t, visible(m), "Run for Broken build")
	if len(c.calls) != 0 || len(c.writes) != 0 {
		t.Fatalf("cancel sent %+v %+v", c.calls, c.writes)
	}
	// The box cancels too.
	shiftR(m)
	key(m, '1', 0)
	contains(t, visible(m), "┌─ Run delegate now")
	key(m, tea.KeyEscape, 0)
	lacks(t, visible(m), "Run delegate now")
	equal(t, len(c.calls), 0)
}

func TestCardMenuRunNowConfirmsAndReportsTheRun(t *testing.T) {
	m, c := triggerBoard(t, 120, PaletteANSI16)
	shiftR(m)
	key(m, tea.KeyEnter, 0)
	_, plain := screen(t, m)
	box := slicesWithPrefix(plain, "┌─ Run delegate now", "└")
	if len(box) == 0 {
		t.Fatalf("no box in\n%s", strings.Join(plain, "\n"))
	}
	equal(t, ansi.StringWidth(box[0]), 66)
	body := strings.Join(box, "\n")
	for _, want := range []string{"│ Subject   Broken build", "│           f1e2d3c4b5a6 · rev 7", "│ Starts    Claude · delegate · Build",
		"│ Check     the daemon re-checks this subject before it applies  │", "│ y confirm   esc cancel"} {
		contains(t, body, want)
	}
	hasLine(t, m, "Keys      y confirm   esc cancel   ? all keys")
	if key(m, 'n', 0) != nil || len(c.calls) != 0 {
		t.Fatal("a key other than y confirmed")
	}
	confirmTrigger(t, m)
	equal(t, len(c.calls), 1)
	equal(t, c.calls[0], triggerCall{"run", owner, "build", brokenID, 8, "overview"})
	hasLine(t, m, "✓ delegate started on Broken build · run run_0123")
	contains(t, m.View().Content, paint("✓ delegate started on Broken build · run run_0123", sgrGreen))
	// The result line outlives refresh ticks and goes with the next key.
	m.Update(refreshTick{})
	contains(t, visible(m), "✓ delegate started")
	key(m, tea.KeyDown, 0)
	lacks(t, visible(m), "✓ delegate started")
}

func TestTriggerFailuresNameTheRefusal(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{
		{daemon.ErrPhaseCapacity, "✕ Build has no free slot"},
		{tracking.ErrConflict, "✕ Subject changed or was removed. Review refreshed evidence and choose again."},
		{daemon.ErrUnavailable, "✕ Daemon disconnected. Reconnect and review current evidence."},
		{daemon.ErrFlowCredential, "✕ Action denied or failed. Review current evidence and CLI status."},
	} {
		m, c := triggerBoard(t, 120, PaletteANSI16)
		c.err = tc.err
		m.focus(stop{"queued-card", tracking.PhaseBuild, tracking.StatusQueued})
		shiftR(m)
		key(m, '1', 0)
		confirmTrigger(t, m)
		hasLine(t, m, tc.want)
		contains(t, m.View().Content, paint(tc.want, sgrRed))
	}
}

func TestCardMenuRequeueUsesTheFencedMove(t *testing.T) {
	m, c := triggerBoard(t, 120, PaletteANSI16)
	shiftR(m)
	key(m, '2', 0)
	body := visible(m)
	for _, want := range []string{"┌─ Requeue in Build", "│ Subject   Broken build", "│ Move      Build · failed → Build · queued", "│ Resets    retry state"} {
		contains(t, body, want)
	}
	confirmTrigger(t, m)
	equal(t, len(c.writes), 1)
	got := c.writes[0]
	if got.at.owner != owner || got.at.task != brokenID || got.revision != 7 || got.move.Phase != tracking.PhaseBuild ||
		got.move.Status != tracking.StatusQueued || got.move.Actor != "overview" {
		t.Fatalf("requeue did not use the fenced same-phase move: %+v (%+v)", got, got.move)
	}
	hasLine(t, m, "✓ Broken build queued in Build · retry state reset")
	equal(t, len(c.calls), 0)

	c.writeErr = tracking.ErrConflict
	shiftR(m)
	key(m, '2', 0)
	confirmTrigger(t, m)
	hasLine(t, m, "✕ Subject changed or was removed. Review refreshed evidence and choose again.")
}

func TestCardMenuRunsTheCardsWatchers(t *testing.T) {
	m, c := triggerBoard(t, 120, PaletteANSI16)
	shiftR(m)
	key(m, '3', 0)
	contains(t, visible(m), "│ Runs      ./ci_green for f1e2d3c4")
	confirmTrigger(t, m)
	equal(t, c.calls[0], triggerCall{"watchers", owner, "build", brokenID, 0, "overview"})
	hasLine(t, m, "✓ ./ci_green started for 1 card · 0 already running")
}

func TestCardMenuDimsUnavailableEntries(t *testing.T) {
	m, c := triggerBoard(t, 120, PaletteANSI16)
	m.saved.flow.ExecutionPaused = true
	shiftR(m)
	hasLine(t, m, "      Run delegate now · execution paused")
	hasLine(t, m, "› [1] Requeue in Build   waits for autopilot order")
	hasLine(t, m, "      Run watchers now · execution paused")
	hasLine(t, m, "1 choose   esc cancel")
	contains(t, m.View().Content, paint("      Run delegate now · execution paused", sgrFaint))
	key(m, '2', 0)
	key(m, '3', 0)
	key(m, tea.KeyDown, 0)
	lacks(t, visible(m), "┌─")
	key(m, '1', 0)
	contains(t, visible(m), "┌─ Requeue in Build")
	key(m, tea.KeyEscape, 0)

	m.saved.flow.ExecutionPaused = false
	m.saved.flow.Source, m.saved.flow.Paused = "repository", []string{"build"}
	shiftR(m)
	hasLine(t, m, "      Run delegate now · phase not trusted")
	hasLine(t, m, "      Run watchers now · phase not trusted")
	key(m, tea.KeyEscape, 0)

	m.saved.flow.Source, m.saved.flow.Paused, m.saved.flow.Problem = "user", nil, "unreadable flow"
	shiftR(m)
	hasLine(t, m, "      Run delegate now · flow paused")
	key(m, tea.KeyEscape, 0)

	// A running card cannot run again or be requeued; the menu offers
	// only its watchers.
	m.saved.flow.Source, m.saved.flow.Problem = "", ""
	m.focus(stop{"busy-card-1", tracking.PhaseBuild, tracking.StatusRunning})
	shiftR(m)
	hasLine(t, m, "      Run delegate now · already running")
	hasLine(t, m, "      Requeue in Build · only failed or complete cards")
	hasLine(t, m, "› [1] Run watchers now   ./ci_green")
	key(m, tea.KeyEnter, 0)
	contains(t, visible(m), "│ Runs      ./ci_green for busy-car")
	key(m, tea.KeyEscape, 0)
	equal(t, len(c.calls), 0)

	// With every entry unavailable the menu does not open: the Task row
	// says there is nothing to run, and y confirms nothing.
	m.saved.flow.ExecutionPaused = true
	shiftR(m)
	hasLine(t, m, "Task      Nothing to run for this card · Shift+R")
	lacks(t, visible(m), "esc cancel")
	key(m, 'y', 0)
	lacks(t, visible(m), "┌─")
	equal(t, len(c.calls), 0)
}

func TestCardMenuOffersOnlyDeclaredTriggers(t *testing.T) {
	m, _ := triggerBoard(t, 120, PaletteANSI16)
	m.saved.flow.Definition.Phases[2].Watchers = nil
	m.saved.flow.Definition.Phases[2].Autopilot = nil
	delete(m.saved.flow.Autopilots, "build")
	shiftR(m)
	hasLine(t, m, "› [1] Requeue in Build   waits for autopilot order")
	lacks(t, visible(m), "Run delegate now")
	lacks(t, visible(m), "Run watchers now")
	contains(t, visible(m), "R run…")
	key(m, tea.KeyEscape, 0)
	if shiftA(m); strings.Contains(visible(m), "automations") {
		t.Fatal("a phase without automations opened the phase menu")
	}

	// Without a card mover and without automations there is no menu: the
	// Task row says there is nothing to run.
	board := desktopBoard(t, boardSnapshot())
	if shiftR(board) == nil || strings.Contains(visible(board), "Run for") || strings.Contains(visible(board), "R run…") {
		t.Fatal("a legacy client opened a card menu")
	}
	hasLine(t, board, "Task      Nothing to run for this card · Shift+R")
	// No selected card, no menu.
	m.focus(stop{status: tracking.StatusQueued})
	m.card = ""
	shiftR(m)
	lacks(t, visible(m), "Run for")
}

func TestPhaseMenuTogglesRestartsAndRunsWatchers(t *testing.T) {
	m, c := triggerBoard(t, 120, PaletteANSI16)
	shiftA(m)
	styled := m.View().Content
	contains(t, styled, paint("Build automations", sgrBold)+paint(" · autopilot on", sgrFaint))
	hasLine(t, m, "› [1] Turn autopilot off")
	hasLine(t, m, "  [2] Restart script       ./poll_reviews.sh")
	hasLine(t, m, "  [3] Run watchers now     ./ci_green · 3 cards")
	// The toggle is now confirmed.
	key(m, '1', 0)
	equal(t, len(c.calls), 0)
	body := visible(m)
	contains(t, body, "┌─ Turn autopilot off")
	contains(t, body, "│ Autopilot on → off")
	contains(t, body, "│ Subject   Build · autopilot rev 2")
	confirmTrigger(t, m)
	equal(t, c.calls[0], triggerCall{"toggle", owner, "build", "", 2, ""})
	hasLine(t, m, "✓ Build autopilot off")
	equal(t, m.saved.flow.Autopilots["build"], tracking.AutopilotState{Revision: 3})

	shiftA(m)
	hasLine(t, m, "› [1] Turn autopilot on")
	hasLine(t, m, "      Restart script · autopilot is off")
	hasLine(t, m, "  [2] Run watchers now    ./ci_green · 3 cards")
	key(m, '3', 0)
	lacks(t, visible(m), "┌─")
	key(m, '1', 0)
	contains(t, visible(m), "│ Autopilot off → on")
	key(m, tea.KeyEscape, 0)

	m.saved.flow.Autopilots["build"] = tracking.AutopilotState{Enabled: true, Revision: 3}
	shiftA(m)
	key(m, '2', 0)
	body = visible(m)
	contains(t, body, "┌─ Restart script")
	contains(t, body, "│ Stops     ./poll_reviews.sh")
	contains(t, body, "│ Starts    ./poll_reviews.sh with its crash backoff reset")
	confirmTrigger(t, m)
	equal(t, c.calls[1], triggerCall{"script", owner, "build", "", 0, "overview"})
	hasLine(t, m, "✓ ./poll_reviews.sh restarted")

	c.watchers = daemon.WatcherRunReceipt{Started: 3, Running: 1}
	shiftA(m)
	key(m, '3', 0)
	contains(t, visible(m), "│ Runs      ./ci_green for 3 cards")
	confirmTrigger(t, m)
	equal(t, c.calls[2], triggerCall{"watchers", owner, "build", "", 0, "overview"})
	hasLine(t, m, "✓ ./ci_green started for 3 cards · 1 already running")

	c.err = tracking.ErrConflict
	shiftA(m)
	key(m, '1', 0)
	confirmTrigger(t, m)
	hasLine(t, m, "✕ Subject changed or was removed. Review refreshed evidence and choose again.")
	equal(t, m.saved.flow.Autopilots["build"], tracking.AutopilotState{Enabled: true, Revision: 3})
}

func TestPhaseMenuDimsWhatCannotRun(t *testing.T) {
	m, _ := triggerBoard(t, 120, PaletteANSI16)
	m.saved.flow.ExecutionPaused = true
	shiftA(m)
	contains(t, visible(m), "Build automations · autopilot paused")
	hasLine(t, m, "› [1] Turn autopilot off")
	hasLine(t, m, "      Restart script · execution paused")
	hasLine(t, m, "      Run watchers now · execution paused")
	key(m, tea.KeyEscape, 0)
	m.saved.flow.ExecutionPaused = false
	m.saved.flow.Source, m.saved.flow.Paused = "repository", []string{"build"}
	shiftA(m)
	hasLine(t, m, "      Restart script · phase not trusted")
	key(m, tea.KeyEscape, 0)
	m.saved.flow.Source, m.saved.flow.Paused, m.saved.flow.Problem = "user", nil, "broken"
	shiftA(m)
	hasLine(t, m, "      Restart script · autopilot paused")
}

func TestOverviewTabMenusUseTheSelectedCardsPhase(t *testing.T) {
	m, c := triggerBoard(t, 120, PaletteANSI16)
	m.selection.phase = 0
	m.saved.all = []boardCard{{triggerSnapshot().Cards[0], tracking.PhaseBuild}}
	shiftA(m)
	contains(t, visible(m), "Build automations")
	key(m, tea.KeyEscape, 0)
	shiftR(m)
	key(m, '1', 0)
	confirmTrigger(t, m)
	equal(t, c.calls[0].phase, "build")
}

func TestBoardStripOffersTheMenus(t *testing.T) {
	m, _ := triggerBoard(t, 120, PaletteANSI16)
	contains(t, visible(m), "c custom prompt   R run…   A automations   h switch to Codex")
	n, _ := triggerBoard(t, 80, PaletteANSI16)
	_, plain := screen(t, n)
	run := slicesWithPrefix(plain, "Run       ", "Run       ")
	if len(run) != 1 || !strings.HasPrefix(run[0], "Run       R run…   A automations    s  delegate in Claude") {
		t.Fatalf("narrow Run row: %q", run)
	}
	for _, line := range plain {
		if strings.HasPrefix(line, "Keys") && (strings.Contains(line, "R run") || strings.Contains(line, "automations")) {
			t.Fatalf("a menu key is on two rows: %q", line)
		}
	}
}

func TestNarrowTriggerBoxSpansTheTerminal(t *testing.T) {
	m, c := triggerBoard(t, 80, PaletteANSI16)
	shiftR(m)
	hasLine(t, m, "› [1] Run delegate now   daemon run · Claude")
	key(m, '1', 0)
	_, plain := screen(t, m)
	box := slicesWithPrefix(plain, "┌─ Run delegate now", "└")
	equal(t, ansi.StringWidth(box[0]), 78)
	contains(t, strings.Join(box, "\n"), "│ Starts    Claude · delegate · Build")
	confirmTrigger(t, m)
	equal(t, len(c.calls), 1)
	hasLine(t, m, "✓ delegate started on Broken build · run run_0123")
}

func TestFailedCardShowsItsRuns(t *testing.T) {
	m, _ := triggerBoard(t, 120, PaletteANSI16)
	m.focus(stop{"queued-card", tracking.PhaseBuild, tracking.StatusQueued})
	styled, plain := screen(t, m)
	i := slices.IndexFunc(plain, func(line string) bool { return strings.Contains(line, "Broken build") })
	contains(t, plain[i], "Broken build")
	contains(t, plain[i], "6/6 runs  f1e2d3c4")
	contains(t, styled[i], paint("6/6 runs  ", sgrRed))
	card := boardCard{tracking.OverviewCard{Status: tracking.StatusComplete, FailedRuns: tracking.RunCount{Runs: 2, Limit: 6}}, tracking.PhaseBuild}
	equal(t, m.cardSchedulingMark(card), "")
}

func TestTriggerHelpDescribesTheMenus(t *testing.T) {
	m, _ := triggerBoard(t, 120, PaletteANSI16)
	_, keys := m.helpKeys()
	help := strings.Join(keys, "\n")
	contains(t, help, "Shift+R\nRun, requeue or run watchers for the selected card")
	contains(t, help, "Shift+A\nAutopilot, script and watchers of this or the card’s phase")
	shiftR(m)
	key(m, '?', 0)
	contains(t, visible(m), "Keys · Automations")
	contains(t, visible(m), "Choose an entry")
	key(m, '?', 0)
	key(m, '1', 0)
	key(m, '?', 0)
	contains(t, visible(m), "Confirm the displayed trigger")
}

func openTriggerDetail(t *testing.T, width int) (*Model, *triggerClient) {
	t.Helper()
	c := &triggerClient{interactionFixture: newInteractionFixture(t), run: daemon.PhaseRunReceipt{RunID: "run_0123456789abcdef"}}
	c.value.Phase, c.value.Status = tracking.PhaseBuild, tracking.StatusFailed
	m := New(t.Context(), c, owner, false)
	m.width, m.height = width, 30
	m.saved = loaded{board: tracking.OverviewSnapshot{OverviewRequest: tracking.OverviewRequest{ProjectID: owner}, Name: "Fixture project"}, flow: triggerFlow()}
	m.hasData = true
	apply(m, m.openDetail(detailLocation{owner: owner, task: c.value.ID}))
	fixedClock(m)
	return m, c
}

func TestTaskDetailsListTheCardTriggers(t *testing.T) {
	m, c := openTriggerDetail(t, 120)
	// Move card and Rename task come first; the rest fold under More,
	// beside the note that g moves without the menu.
	contains(t, visible(m), "Actions  [a] Move card  [a2] Rename task  [a] More workflow actions")
	contains(t, visible(m), "g moves too · the others ask to confirm")
	key(m, 'a', 0)
	key(m, '3', 0)
	contains(t, visible(m), "┌─ Run delegate now")
	contains(t, visible(m), "│ Subject   Original task")
	contains(t, visible(m), "│           task-1 · rev 4")
	confirmTrigger(t, m)
	equal(t, c.calls[0], triggerCall{"run", owner, "build", "task-1", 5, "overview"})
	contains(t, visible(m), "✓ delegate started on Original task · run run_0123")

	// A running task offers only what it can run.
	c.value.Status = tracking.StatusRunning
	apply(m, m.loadDetail())
	contains(t, visible(m), "Actions  [a] Move card  [a2] Rename task  [a3] Run watchers now   ")

	// Narrow terminals list the triggers first, and drop the note rather
	// than fold the first action under More.
	n, _ := openTriggerDetail(t, 80)
	rows := detailScreen(n)
	i := slices.IndexFunc(rows, func(row string) bool { return strings.HasPrefix(row, "Actions") })
	if i < 0 || rows[i] != "Actions  [a] Run delegate now  [a2] Requeue in Build  [a] More workflow actions" {
		t.Fatalf("narrow Actions row: %q", rows)
	}
	key(n, 'a', 0)
	contains(t, visible(n), "› [1] Run delegate now")
	contains(t, visible(n), "[4] Move card")
}

func TestTaskDetailsShiftROpensTheCardMenu(t *testing.T) {
	m, c := openTriggerDetail(t, 120)
	keys := detailScreen(m)
	for _, row := range keys {
		if strings.HasPrefix(row, "Keys") && strings.Contains(row, "R ") {
			t.Fatalf("the Keys row duplicates the trigger: %q", row)
		}
	}
	shiftR(m)
	hasLine(t, m, "Run for Original task task-1")
	hasLine(t, m, "› [1] Run delegate now   daemon run · Claude")
	hasLine(t, m, "1–3 choose   esc cancel")
	key(m, tea.KeyEscape, 0)
	lacks(t, visible(m), "Run for Original task")
	contains(t, visible(m), "Actions  [a] Move card")
	shiftR(m)
	key(m, '3', 0)
	confirmTrigger(t, m)
	equal(t, c.calls[0], triggerCall{"watchers", owner, "build", "task-1", 0, "overview"})
	_, help := m.helpKeys()
	contains(t, strings.Join(help, "\n"), "Shift+R\nRun, requeue or run watchers for this card")
}

func TestTriggerMenusInEveryPalette(t *testing.T) {
	for _, p := range []Palette{PaletteANSI16, PaletteTrueColor, PaletteNoColor} {
		m, _ := triggerBoard(t, 120, p)
		views := []string{}
		shiftR(m)
		m.saved.flow.ExecutionPaused = true
		key(m, tea.KeyEscape, 0)
		shiftR(m)
		views = append(views, m.View().Content)
		key(m, '1', 0)
		views = append(views, m.View().Content)
		confirmTrigger(t, m)
		views = append(views, m.View().Content)
		for _, view := range views {
			assertOnlyStyles(t, view)
			colours, params := sgrUse(view)
			switch p {
			case PaletteNoColor:
				if len(colours) != 0 || slices.ContainsFunc(params, func(s string) bool { return len(s) == 2 && s[0] == '3' }) {
					t.Fatalf("NO_COLOR drew colour: %q %q", colours, params)
				}
			case PaletteTrueColor:
				for _, colour := range colours {
					if !slices.Contains(themeColours(), colour) && !strings.HasPrefix(colour, "48;") {
						t.Fatalf("truecolor drew %s", colour)
					}
				}
			}
		}
		contains(t, ansi.Strip(views[2]), "✓ Broken build queued in Build · retry state reset")
		contains(t, views[2], m.tint("✓ Broken build queued in Build · retry state reset", toneSuccess))
	}
}

func TestSidebarShowsRunOutcomes(t *testing.T) {
	f := newInteractionFixture(t)
	f.status.Candidates = []tracking.RunID{"failed", "manual", "past", "legacy", "unknown"}
	f.status.CandidateDetails = map[tracking.RunID]tracking.RunDetails{
		"failed": {Phase: f.value.Phase, Adapter: "claude", StartedAt: fakeNow.Add(-4 * time.Minute), Outcome: tracking.RunFailed,
			Attempt: 6, Limit: 6, Reason: "exit status 1 \x1b[31mwithout a report"},
		"manual": {Phase: f.value.Phase, Adapter: "codex", StartedAt: fakeNow.Add(-10 * time.Minute), Outcome: tracking.RunReported,
			Manual: true, Attempt: 1, Limit: 6},
		"past":    {Phase: tracking.PhaseBuild, Adapter: "claude", StartedAt: fakeNow.Add(-time.Hour), Outcome: tracking.RunTimedOut},
		"legacy":  {Phase: tracking.PhaseBuild, Adapter: "claude", StartedAt: fakeNow.Add(-2 * time.Hour)},
		"unknown": {Phase: tracking.PhaseBuild, Adapter: "codex", StartedAt: fakeNow.Add(-3 * time.Hour), Manual: true},
	}
	m := openFixture(t, f, detailLocation{owner: owner, task: f.value.ID})
	m.height = 40
	view := visible(m)
	for _, want := range []string{
		"│ ✕ Claude · run 6/6 · failed · 4m ago",
		"│   exit status 1  [31mwithout a report",
		"│ ✓ Codex · run 1/6 · manual · reported · 10",
		"│ ✕ Claude · Build · timed out · 1h ago",
		"│ ◇ Claude · Build · daemon run · 2h ago",
		"│ ◇ Codex · Build · manual · daemon run · 3h",
	} {
		contains(t, view, want)
	}
	styled := m.View().Content
	assertOnlyStyles(t, styled)
	contains(t, styled, paint("✕", sgrRed)+" "+paint("Claude · run 6/6 · failed · 4m ago", sgrFaint))
	contains(t, styled, paint("✓", sgrGreen)+" \x1b[2mCodex · run 1/6 · manual · reported")
	contains(t, styled, paint("◇ Claude · Build · daemon run · 2h ago", sgrFaint))
	contains(t, styled, "  "+paint("exit status 1  [31mwithout a report", sgrFaint))

	// Narrow terminals keep the marker, the run count and the age once A
	// expands the folded sidebar.
	m.width, m.height = 80, 60
	f.status.Candidates = []tracking.RunID{"failed", "manual", "legacy"}
	apply(m, m.loadDetail())
	key(m, 'A', 0)
	view = visible(m)
	contains(t, view, "✕ Claude · 6/6 · 4m\n")
	contains(t, view, "✓ Codex · 1/6 · manual · 10m\n")
	contains(t, view, "◇ Claude · Build · daemon run · 2h ago")
	lacks(t, view, "exit status 1")
}

func TestPhaseMenuCountsThePageWithoutPhaseCountsAndQuits(t *testing.T) {
	m, _ := triggerBoard(t, 120, PaletteANSI16)
	m.saved.board.PhaseCounts = nil
	shiftA(m)
	hasLine(t, m, "  [3] Run watchers now     ./ci_green · 3 cards")
	quits(t, key(m, 'q', 0))

	// Before the first snapshot there is no phase menu.
	c := &triggerClient{interactionFixture: newInteractionFixture(t)}
	empty := New(t.Context(), c, owner, false)
	empty.selection.phase = 3
	if shiftA(empty); empty.menu != nil {
		t.Fatal("a phase menu opened without data")
	}
}

// The daemon triggers only queued cards, so running a failed or complete
// card now first requeues it with the fenced move and then triggers the
// requeued revision.
func TestRunNowRequeuesAFailedCardFirst(t *testing.T) {
	m, c := triggerBoard(t, 120, PaletteANSI16)
	shiftR(m)
	key(m, '1', 0)
	body := visible(m)
	contains(t, body, "│ Move      Build · failed → Build · queued")
	contains(t, body, "│ Starts    Claude · delegate · Build")
	confirmTrigger(t, m)
	equal(t, len(c.writes), 1)
	if got := c.writes[0]; got.revision != 7 || got.move.Status != tracking.StatusQueued || got.move.Phase != tracking.PhaseBuild || got.move.Actor != "overview" {
		t.Fatalf("run now did not requeue with the fenced move: %+v (%+v)", got, got.move)
	}
	equal(t, len(c.calls), 1)
	equal(t, c.calls[0], triggerCall{"run", owner, "build", brokenID, 8, "overview"})
	hasLine(t, m, "✓ delegate started on Broken build · run run_0123")

	// A refused trigger leaves the card queued and says so.
	c.err = daemon.ErrPhaseCapacity
	m.focus(stop{brokenID, tracking.PhaseBuild, tracking.StatusFailed})
	shiftR(m)
	key(m, '1', 0)
	confirmTrigger(t, m)
	hasLine(t, m, "✕ Broken build queued in Build, not started: Build has no free slot")

	// A failed move sends no trigger.
	c.err, c.writeErr = nil, tracking.ErrConflict
	calls := len(c.calls)
	shiftR(m)
	key(m, '1', 0)
	confirmTrigger(t, m)
	equal(t, len(c.calls), calls)
	hasLine(t, m, "✕ Subject changed or was removed. Review refreshed evidence and choose again.")
}

func TestRunNowTriggersAQueuedCardDirectly(t *testing.T) {
	m, c := triggerBoard(t, 120, PaletteANSI16)
	m.focus(stop{"queued-card", tracking.PhaseBuild, tracking.StatusQueued})
	shiftR(m)
	hasLine(t, m, "      Requeue in Build · only failed or complete cards")
	key(m, '1', 0)
	lacks(t, visible(m), "│ Move")
	confirmTrigger(t, m)
	equal(t, len(c.writes), 0)
	equal(t, len(c.calls), 1)
	equal(t, c.calls[0], triggerCall{"run", owner, "build", "queued-card", 1, "overview"})
}

func TestRunNowNeedsAnEligibleStatus(t *testing.T) {
	m, _ := triggerBoard(t, 120, PaletteANSI16)
	snapshot := triggerSnapshot()
	snapshot.Cards = append(snapshot.Cards, tracking.OverviewCard{TaskID: "held-card-1", Revision: 3, Title: "Held build", Status: tracking.StatusBlocked})
	m.save(loaded{location: m.selection, board: snapshot, flow: triggerFlow()})
	m.focus(stop{"held-card-1", tracking.PhaseBuild, tracking.StatusBlocked})
	shiftR(m)
	hasLine(t, m, "      Run delegate now · only queued, failed or complete cards")
}
