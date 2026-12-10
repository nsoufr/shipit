package overview

import (
	"fmt"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/tracking"
)

// Harness is an interactive harness a dispatch opens in this terminal.
type Harness string

const (
	Claude Harness = "claude"
	Codex  Harness = "codex"
)

// Name is the harness name shown to people.
func (h Harness) Name() string {
	if h == Codex {
		return "Codex"
	}
	return "Claude"
}

// phaseSkill is the bundled skill of a canonical phase and the configured
// role whose harness it opens by default. Ship has neither.
type phaseSkill struct{ skill, role string }

var phaseSkills = map[tracking.Phase]phaseSkill{
	tracking.PhaseBacklog: {"shipit-investigate", "investigate"},
	tracking.PhaseShaping: {"shipit-shape", "shape"},
	tracking.PhaseBuild:   {"shipit-delegate", "build"},
	tracking.PhaseQA:      {"shipit-qa", "qa"},
}

// promptLimit bounds a custom prompt in bytes.
const promptLimit = 4000

// Dispatch is the explicit request, after review, to open a fresh harness
// session for one task. Prompt is the complete initial prompt.
type Dispatch struct {
	ProjectID project.ID
	TaskID    tracking.TaskID
	Harness   Harness
	Skill     string
	Prompt    string
}

// Dispatch is nonzero only after an explicit dispatch confirmation.
func (m *Model) Dispatch() Dispatch { return m.dispatch }

// SetRoles supplies the configured harness of each role for a project.
// Without it, every phase defaults to Claude.
func (m *Model) SetRoles(roles func(project.ID) map[string]Harness) { m.roles = roles }

// dispatchPhase is the phase whose skill and harness apply: monitoring
// cards belong to their delivered Ship task.
func dispatchPhase(phase tracking.Phase) tracking.Phase {
	if phase == tracking.PhaseTAD {
		return tracking.PhaseShip
	}
	return phase
}

// harnessFor is the harness chosen with h for this session, else the
// project's configured role harness, else Claude.
func (m *Model) harnessFor(owner project.ID, phase tracking.Phase) Harness {
	if h, ok := m.harnesses[phase]; ok {
		return h
	}
	if role := phaseSkills[phase].role; m.roles != nil && role != "" {
		if h := m.roles(owner)[role]; h == Claude || h == Codex {
			return h
		}
	}
	return Claude
}

func (m *Model) toggleHarness(owner project.ID, phase tracking.Phase) {
	next := Codex
	if m.harnessFor(owner, phase) == Codex {
		next = Claude
	}
	if m.harnesses == nil {
		m.harnesses = make(map[tracking.Phase]Harness)
	}
	m.harnesses[phase] = next
}

// actionRow features the dispatch keys: the phase skill when the phase has
// one, a custom prompt and the harness both open.
func actionRow(skill string, h Harness, more bool) string {
	var parts []string
	add := func(key, label string) { parts = append(parts, paint(key, sgrBold, sgrCyan)+" "+label) }
	if skill != "" {
		add("s", "Run "+skill+" → "+h.Name())
	}
	add("c", "Custom prompt → "+h.Name())
	add("h", "Harness: "+h.Name())
	if more {
		add("a", "More actions")
	}
	return strings.Join(parts, "   ")
}

// boardActions previews the selected card's actions by its displayed
// phase. The review that follows uses the canonical task.
func (m *Model) boardActions() string {
	if !m.hasData || m.card == "" {
		return ""
	}
	phase := dispatchPhase(m.cardPhase)
	return actionRow(phaseSkills[phase].skill, m.harnessFor(m.selection.owner, phase), false)
}

// boardDispatch opens the selected task and, once its canonical record
// loads, the requested dispatch.
func (m *Model) boardDispatch(key string) tea.Cmd {
	if key == "h" {
		if m.card != "" {
			m.toggleHarness(m.selection.owner, dispatchPhase(m.cardPhase))
		}
		return nil
	}
	if !m.hasData || m.loadErr != nil || m.card == "" {
		return nil
	}
	cmd := m.openDetail(detailLocation{owner: m.selection.owner, task: m.card})
	m.detail().pending = key
	return cmd
}

// taskLoaded reports whether the view holds a current canonical task.
func (d *detailState) taskLoaded() bool {
	return d.task != "" && !d.loading && !d.busy && d.data.err == nil
}

func (m *Model) detailActions(d *detailState) string {
	if !d.taskLoaded() || d.confirmation != nil {
		return ""
	}
	t := d.data.task
	phase := dispatchPhase(t.Phase)
	skill := ""
	if skillGap(t) == "" {
		skill = phaseSkills[phase].skill
	}
	return actionRow(skill, m.harnessFor(d.owner, phase), true)
}

// skillGap explains why the canonical task has no phase skill to run.
func skillGap(t tracking.Task) string {
	phase := dispatchPhase(t.Phase)
	switch {
	case t.Stopped:
		return "Stopped tasks have no phase skill. Press c for a custom prompt."
	case t.ExternalReview:
		return "External reviews have no phase skill. Press c for a custom prompt."
	case phaseSkills[phase].skill == "":
		name := safe(string(phase))
		if i := slices.Index(phases, phase); i >= 0 {
			name = phaseNames[i]
		}
		return name + " has no phase skill. Press c for a custom prompt."
	}
	return ""
}

// dispatchKey handles s, c and h on a loaded task.
func (m *Model) dispatchKey(d *detailState, key string) {
	t := d.data.task
	switch key {
	case "h":
		m.toggleHarness(d.owner, dispatchPhase(t.Phase))
	case "s":
		if gap := skillGap(t); gap != "" {
			d.output = gap
			return
		}
		d.confirmation = m.dispatchReview(d, phaseSkills[dispatchPhase(t.Phase)].skill)
	default:
		d.confirmation = m.dispatchReview(d, "")
	}
}

func (m *Model) dispatchReview(d *detailState, skill string) *confirmation {
	t := d.data.task
	request := Dispatch{ProjectID: d.owner, TaskID: t.ID, Harness: m.harnessFor(d.owner, dispatchPhase(t.Phase)), Skill: skill}
	c := &confirmation{chosen: true, items: []intent{dispatchIntent(t, request)}}
	if skill == "" {
		c.inputs, c.limit = []inputField{{"Prompt", "Prompt for " + request.Harness.Name() + " (Ctrl-J adds a line)"}}, promptLimit
	}
	return c
}

func dispatchIntent(t tracking.Task, request Dispatch) intent {
	label := "Custom prompt to " + request.Harness.Name()
	if request.Skill != "" {
		label = "Run " + request.Skill + " in " + request.Harness.Name()
	}
	return intent{label: label, subject: fmt.Sprintf("Task %s · revision %d · %s", t.ID, t.Revision, safe(string(t.Phase))),
		dispatch: request, task: t}
}

// dispatchPrompt is the initial prompt: the skill invocation or the custom
// prompt with one line of task context. It never starts with a dash.
func dispatchPrompt(request Dispatch, t tracking.Task, custom string) string {
	brief := fmt.Sprintf("Shipit task %s in project %s (%s, revision %d): %s", t.ID, request.ProjectID, safe(string(t.Phase)), t.Revision, safe(t.Title))
	if request.Skill == "" {
		return brief + "\n\n" + custom
	}
	mark := "/"
	if request.Harness == Codex {
		mark = "$"
	}
	return mark + request.Skill + " " + brief
}

// launchKey handles the reviewed dispatch: h switches the harness and
// Enter or y opens it.
func (m *Model) launchKey(d *detailState, c *confirmation, key string) tea.Cmd {
	item := c.items[c.index]
	switch key {
	case "h":
		m.toggleHarness(d.owner, dispatchPhase(item.task.Phase))
		item.dispatch.Harness = m.harnessFor(d.owner, dispatchPhase(item.task.Phase))
		c.items[c.index] = dispatchIntent(item.task, item.dispatch)
	case "enter", "y":
		request := item.dispatch
		request.Prompt = dispatchPrompt(request, item.task, strings.Join(c.values, ""))
		d.confirmation = nil
		m.dispatch = request
		return tea.Quit
	}
	return nil
}
