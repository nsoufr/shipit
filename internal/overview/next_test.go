package overview

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/contribyard/shipit/internal/tracking"
)

func TestSuggestionsFollowTypedState(t *testing.T) {
	all := []tracking.DecisionAction{tracking.Release, tracking.Repair, tracking.RetryQA, tracking.ReturnToShaping,
		tracking.Stop, tracking.Complete}
	for _, c := range []struct {
		name      string
		phase     tracking.Phase
		status    tracking.Status
		text      string
		blocked   string
		decisions []tracking.DecisionAction
	}{
		{"backlog", tracking.PhaseBacklog, tracking.StatusWaitingForUser, "", "", nil},
		{"shaping waiting", tracking.PhaseShaping, tracking.StatusWaitingForUser, "", "", nil},
		{"build running", tracking.PhaseBuild, tracking.StatusRunning, "", "", nil},
		{"build failed", tracking.PhaseBuild, tracking.StatusFailed,
			"a → Request repair · Return to shaping · Stop · Mark done outside Shipit  or  shipit task decision retry-qa",
			"shipit-delegate acts only in a running daemon Build run, and this task is failed. Record a decision first: a → Request repair · Return to shaping · Stop · Mark done outside Shipit.",
			[]tracking.DecisionAction{tracking.Repair, tracking.ReturnToShaping, tracking.Stop, tracking.Complete}},
		{"qa queued", tracking.PhaseQA, tracking.StatusQueued, "",
			"shipit-qa acts only in a running daemon QA run, and this task is queued. The daemon starts the run when execution is enabled.", nil},
		{"stopped", tracking.PhaseShaping, tracking.StatusBlocked, "a → Return to shaping · Mark done outside Shipit", "",
			[]tracking.DecisionAction{tracking.ReturnToShaping, tracking.Complete}},
		{"completed", tracking.PhaseShip, tracking.StatusComplete, "a → Return to shaping", "",
			[]tracking.DecisionAction{tracking.ReturnToShaping}},
	} {
		t.Run(c.name, func(t *testing.T) {
			decisions := all
			if c.decisions != nil {
				decisions = append(append([]tracking.DecisionAction{}, c.decisions...), tracking.RetryQA)
				if c.status != tracking.StatusFailed {
					decisions = c.decisions
				}
			}
			n := suggest(c.phase, c.status, decisions)
			equal(t, n.text(), c.text)
			equal(t, n.blocked, c.blocked)
			if !reflect.DeepEqual(n.decisions, c.decisions) {
				t.Fatalf("decisions = %v", n.decisions)
			}
		})
	}
	equal(t, statusText("unknown"), "unknown")
}

func TestStoppedTaskSuggestsAndRecordsCompletion(t *testing.T) {
	f := newInteractionFixture(t)
	f.value.Phase, f.value.Status, f.value.Stopped = tracking.PhaseBuild, tracking.StatusBlocked, true
	f.value.Plan = tracking.PlanVersion{ArtifactID: "plan", Version: 1}
	m := New(t.Context(), f, owner, false)
	m.height = 40
	apply(m, m.openDetail(detailLocation{owner: owner, task: f.value.ID}))
	view := visible(m)
	contains(t, view, "Next: a → Return to shaping · Mark done outside Shipit")
	contains(t, view, "Stopped tasks have no phase skill.")
	key(m, 's', 0)
	contains(t, visible(m), "Stopped tasks have no phase skill. Press c for a custom prompt.")
	key(m, 'a', 0)
	items := m.detail().confirmation.items
	if len(items) != 3 || items[0].decision.Action != tracking.ReturnToShaping || items[1].decision.Action != tracking.Complete || items[2].move == nil {
		t.Fatalf("stopped actions = %+v", items)
	}
	key(m, tea.KeyDown, 0)
	key(m, tea.KeyEnter, 0)
	contains(t, visible(m), "Actor (audit label)")
	enterText(m, "Nando")
	key(m, tea.KeyEnter, 0)
	contains(t, visible(m), "Why the work is done outside Shipit")
	enterText(m, "Delivered on main")
	key(m, tea.KeyEnter, 0)
	enterText(m, "ABC1234 abc1234")
	key(m, tea.KeyEnter, 0)
	key(m, 'y', 0)
	contains(t, visible(m), "Enter a note and unique commit references")
	for _, value := range []string{"Nando", "Delivered on main", "1 2 3 4 5 6 7 8 9"} {
		enterText(m, value)
		key(m, tea.KeyEnter, 0)
	}
	key(m, 'y', 0)
	contains(t, visible(m), "Enter at most 8 commit references")
	for _, value := range []string{"Nando", "Delivered on main", "ABC1234 def5678"} {
		enterText(m, value)
		key(m, tea.KeyEnter, 0)
	}
	view = visible(m)
	contains(t, view, "Delivered on main")
	contains(t, view, "plan plan/1")
	f.writeErr = tracking.ErrDecisionClaim
	cmd := key(m, 'y', 0)
	if cmd == nil {
		t.Fatalf("not submitted:\n%s", visible(m))
	}
	apply(m, apply(m, cmd))
	contains(t, visible(m), "A run holds this task.")
	want := tracking.DecisionInput{Action: tracking.Complete, Plan: f.value.Plan, Actor: "Nando", Note: "Delivered on main"}
	want.Commits[0], want.Commits[1] = "abc1234", "def5678"
	if len(f.writes) != 1 || f.writes[0].decision != want || f.writes[0].revision != f.value.Revision {
		t.Fatalf("complete writes = %+v", f.writes)
	}
}

func TestDecisionRefusalOutcomes(t *testing.T) {
	for err, want := range map[error]string{
		tracking.ErrDecisionClaim:     "A run holds this task.",
		tracking.ErrDecisionDelivered: "delivery is already confirmed",
		tracking.ErrDecisionChildren:  "A child task is not delivered or done.",
		tracking.ErrDecisionStopped:   "no longer allows this decision",
		tracking.ErrDecisionState:     "no longer allows this decision",
		tracking.ErrDecisionRevision:  "Subject changed",
		errors.New("other"):           "Action denied",
	} {
		if got := actionOutcome(err, "ok"); !strings.Contains(got, want) {
			t.Fatalf("%v: %q", err, got)
		}
	}
}

func TestBuildDispatchGuardNamesTheDecision(t *testing.T) {
	f := newInteractionFixture(t)
	f.value.Phase, f.value.Status = tracking.PhaseBuild, tracking.StatusFailed
	f.value.Plan = tracking.PlanVersion{ArtifactID: "plan", Version: 1}
	m := New(t.Context(), f, owner, false)
	m.height = 40
	apply(m, m.openDetail(detailLocation{owner: owner, task: f.value.ID}))
	view := visible(m)
	if strings.Contains(view, "[s]") {
		t.Fatalf("failed Build offered its skill:\n%s", view)
	}
	contains(t, view, "Record a decision first")
	if cmd := key(m, 's', 0); cmd != nil {
		t.Fatal("s launched a Build skill without a run")
	}
	equal(t, m.detail().output, "shipit-delegate acts only in a running daemon Build run, and this task is failed. Record a decision first: a → Request repair · Return to shaping · Stop · Mark done outside Shipit. Press c for a custom prompt.")
	if m.Dispatch().TaskID != "" {
		t.Fatal("guard dispatched")
	}
}

func TestBoardRunRowSuggestsDecisions(t *testing.T) {
	for _, p := range []Palette{PaletteANSI16, PaletteTrueColor} {
		f := newInteractionFixture(t)
		m := dispatchBoard(t, f, 3, nil)
		m.SetPalette(p)
		m.saved.board.Cards[0].Status = tracking.StatusBlocked
		m.saved.board.Cards[0].Decisions = []tracking.DecisionAction{tracking.ReturnToShaping, tracking.Complete}
		styled, plain := screen(t, m)
		equal(t, plain[22], "Run       Next ⏎ a Return to shaping · Mark done outside Shipit   c custom prompt   h switch to Codex")
		contains(t, styled[22], m.tint("Next ", toneDim)+paint("⏎ a", sgrBold)+" "+m.tint("Return to shaping · Mark done outside Shipit", toneDim))
		m.saved.board.Cards[0].Status = tracking.StatusFailed
		m.saved.board.Cards[0].Decisions = []tracking.DecisionAction{tracking.Repair, tracking.RetryQA}
		_, plain = screen(t, m)
		equal(t, plain[22], "Run       Next ⏎ a Request repair   shipit task decision retry-qa   c custom prompt   h switch to Codex")
		m.saved.board.Cards[0].Decisions = []tracking.DecisionAction{tracking.RetryQA}
		_, plain = screen(t, m)
		equal(t, plain[22], "Run       Next shipit task decision retry-qa   c custom prompt   h switch to Codex")
	}
}

func TestOneLineDispatchAndCompletedGap(t *testing.T) {
	o := offer{harness: Claude, next: nextStep{decisions: []tracking.DecisionAction{tracking.ReturnToShaping}}}
	contains(t, o.row(), "Next: a → Return to shaping")
	equal(t, skillGap(tracking.Task{Phase: tracking.PhaseShip, Status: tracking.StatusComplete}), "Tasks completed outside Shipit have no phase skill.")
}
