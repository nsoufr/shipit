package overview

import (
	"errors"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/contribyard/shipit/internal/flow"
	"github.com/contribyard/shipit/internal/project"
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
		if name == "alpha" {
			return doc, true, nil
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
	contains(t, m.runActions(o), "choose a phase skill")
	m.width, m.height = 120, 24
	contains(t, visible(m), "s  zeta · default   s2  alpha")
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

func TestTask60SkillStatusReusedAcrossRenders(t *testing.T) {
	f := newInteractionFixture(t)
	m := openFixture(t, f, detailLocation{owner: owner, task: f.value.ID})
	m.width = 180
	d := m.detail()
	d.flow.Definition = flow.Definition{Phases: []flow.Phase{{Name: string(f.value.Phase), Skills: map[string]string{
		"alpha": "alpha/SKILL.md", "beta": "beta/SKILL.md",
	}}}}
	dir := "/work/first"
	m.SetDispatchCheck(func(project.ID, Harness) (string, string) { return dir, "" })
	var checked []string
	m.SetProjectSkill(func(_ tracking.FlowView, _ tracking.Phase, h Harness, name string) (skills.Document, bool, error) {
		checked = append(checked, h.Name()+"/"+name)
		return skills.Document{}, h == Codex, nil
	})
	contains(t, visible(m), "alpha · sent inline")
	visible(m)
	equal(t, strings.Join(checked, ","), "Claude/alpha,Claude/beta")
	key(m, 'h', 0)
	if strings.Contains(visible(m), "sent inline") {
		t.Fatal("switching harness kept Claude installation status")
	}
	equal(t, len(checked), 4)
	dir = "/work/second"
	visible(m)
	equal(t, len(checked), 6)
	d.flow.AcceptedDigest = "new-source"
	visible(m)
	equal(t, len(checked), 8)
	key(m, 's', 0)
	heading, keys := m.helpKeys()
	equal(t, heading, "Phase skills")
	contains(t, strings.Join(keys, "\n"), "1–9 / ⏎")
}
