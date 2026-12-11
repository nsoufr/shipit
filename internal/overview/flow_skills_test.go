package overview

import (
	"errors"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/contribyard/shipit/internal/flow"
	"github.com/contribyard/shipit/internal/skills"
	"github.com/contribyard/shipit/internal/tracking"
)

func TestFlowSkillPickerAndReviewHandleUnavailableSource(t *testing.T) {
	f := newInteractionFixture(t)
	f.value.Phase = "inspect"
	m := New(t.Context(), f, owner, false)
	view := tracking.FlowView{ProjectID: owner, Source: "user", Definition: flow.Definition{
		Phases: []flow.Phase{{Name: "inspect", Skills: map[string]string{"alpha": "alpha/SKILL.md", "zeta": "zeta/SKILL.md"},
			Autopilot: &flow.Autopilot{Skill: "zeta", Harness: "codex"}}}, Done: "inspect",
	}}
	m.saved.flow = view
	m.card, m.cardPhase, m.hasData = f.value.ID, f.value.Phase, true
	doc, err := (skills.Source{}).Skill("shipit-shape", "shipit-shape/SKILL.md")
	if err != nil {
		t.Fatal(err)
	}
	reviewed := false
	broken := true
	m.SetProjectSkill(func(_ tracking.FlowView, _ tracking.Phase, harness Harness, name string) (skills.Document, bool, error) {
		if name != "zeta" {
			t.Fatalf("autopilot skill did not sort first: %q", name)
		}
		if broken || harness == Claude {
			return skills.Document{}, false, errors.New("source changed")
		}
		reviewed = true
		return doc, false, nil
	})
	apply(m, m.openDetail(detailLocation{owner: owner, task: f.value.ID}))
	d := m.detail()
	o := m.phaseOffer(owner, view, f.value.Phase, phaseChoices(view, f.value.Phase))
	contains(t, o.row(), "Choose a phase skill")
	contains(t, m.runActions(o), "choose a phase skill")
	contains(t, strings.Join(o.panel(66), "\n"), "Choose a phase skill")
	if len(phaseChoices(view, "missing")) != 0 {
		t.Fatal("unknown phase offered a skill")
	}
	m.dispatchKey(d, "s")
	contains(t, visible(m), "Choose a phase skill")
	key(m, tea.KeyEnter, 0)
	if d.confirmation != nil || !strings.Contains(d.output, "source changed") {
		t.Fatalf("picker accepted unavailable source: %+v", d.confirmation)
	}
	broken = false
	m.dispatchKey(d, "s")
	key(m, tea.KeyEnter, 0)
	if !reviewed || d.confirmation == nil || len(d.confirmation.inputs) != 0 {
		t.Fatal("picker did not enter the launch review directly")
	}
	m.confirmKey("h")
	if d.confirmation != nil || m.Dispatch().TaskID != "" {
		t.Fatal("switching to a harness with an unavailable skill kept the review")
	}

	// A single skill uses the same trust check without opening the picker.
	delete(view.Definition.Phases[0].Skills, "alpha")
	m.toggleHarness(d.flow, d.data.task.Phase)
	if preview, ok := m.boardOffer(); !ok || preview.skill != "zeta" || !preview.inline {
		t.Fatalf("sole phase skill did not use reviewed install status: %+v", preview)
	}
	broken = true
	m.dispatchKey(d, "s")
	if d.confirmation != nil || !strings.Contains(d.output, "source changed") {
		t.Fatal("an unavailable single skill opened a review")
	}

	d.flow.Source = "default"
	d.flow.Definition = flow.Default()
	d.data.task.Phase = tracking.PhaseShip
	equal(t, d.skillGap(), "")
	equal(t, strings.Join(phaseChoices(d.flow, tracking.PhaseShip), ","), "shipit-ship")
	d.data.task.Stopped = true
	equal(t, d.skillGap(), "")
}
