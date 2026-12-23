package overview

import (
	"fmt"

	tea "charm.land/bubbletea/v2"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/tracking"
)

func (d *detailState) projectSession() bool {
	return d.panel == projectSessions || d.panel == projectTalks
}

func (m *Model) customProjectHarness() Harness {
	if m.projectHarness == Codex {
		return Codex
	}
	return Claude
}

// SetProjectDispatchCheck supplies the repository and harness precheck
// for project sessions, which require a registered repository.
func (m *Model) SetProjectDispatchCheck(check func(project.ID, Harness) (dir, blocked string)) {
	m.checkProject = check
}

func (m *Model) projectTarget(owner project.ID, h Harness) (string, string) {
	if m.checkProject == nil {
		return m.dispatchTarget(owner, h)
	}
	dir, blocked := m.checkProject(owner, h)
	return dir, safe(blocked)
}

func hasProjectSkills(view tracking.FlowView) bool {
	for _, phase := range view.Definition.Phases {
		if len(phase.Skills) > 0 {
			return true
		}
	}
	return false
}

func (m *Model) projectProfile(owner project.ID, h Harness, phase tracking.Phase) string {
	if profile := m.launchProfile(owner, h, phase); profile != "" {
		return profile
	}
	return h.Name() + " · harness default"
}

func (m *Model) projectDispatchTarget(d *detailState, request *Dispatch) bool {
	dir, blocked := m.projectTarget(d.owner, request.Harness)
	if blocked != "" {
		d.output = blocked
		return false
	}
	request.Dir = dir
	d.output = ""
	return true
}

func (m *Model) projectDispatchKey(d *detailState, key string) {
	if key == "h" {
		m.projectHarness = m.customProjectHarness().other()
		d.output = ""
		return
	}
	c := &confirmation{background: m.sessions != nil}
	if key == "c" {
		h := m.customProjectHarness()
		request := Dispatch{ProjectID: d.owner, Harness: h}
		if !m.projectDispatchTarget(d, &request) {
			return
		}
		c.chosen = true
		c.items = []intent{m.dispatchIntent(tracking.Task{}, request)}
		c.inputs, c.limit = []inputField{{"Prompt", "Prompt for " + h.Name() + " (Shift+Enter adds a line)"}}, promptLimit
	} else {
		for _, phase := range d.flow.Definition.Phases {
			p := tracking.Phase(phase.Name)
			for _, skill := range phaseChoices(d.flow, p) {
				request := Dispatch{ProjectID: d.owner, Harness: m.phaseHarness(d.flow, p), Skill: skill, Phase: p}
				c.items = append(c.items, intent{label: safe(phase.Name) + " / " + safe(skill), dispatch: request})
			}
		}
		if len(c.items) == 0 {
			return
		}
		c.skillPicker = true
		d.output = ""
	}
	d.confirmation = c
}

func (m *Model) projectSessionRows(d *detailState) []detailRow {
	h := m.customProjectHarness()
	dir, blocked := m.projectTarget(d.owner, h)
	rows := []detailRow{headingRow("Dispatch → " + h.Name())}
	skills := hasProjectSkills(d.flow)
	if skills {
		rows = append(rows, textRow(m.agentKey("s")+" Choose a phase skill"))
	}
	prompt := m.agentKey("c")
	if blocked != "" {
		prompt = m.tint("[c]", toneDim)
	}
	rows = append(rows, textRow(prompt+" Custom prompt   "+m.agentKey("h")+" Switch custom prompts to "+h.other().Name()))
	if !skills {
		rows = append(rows, textRow("No phase skills in this project's flow."))
	}
	if blocked != "" {
		rows = append(rows, textRow(m.tint("✕ "+blocked, toneWarning)))
	}
	if dir != "" {
		rows = append(rows, textRow("In "+safe(dir)))
	}
	rows = append(rows, textRow(m.projectProfile(d.owner, h, "")))
	if note := m.harnessNote(h); note != "" {
		rows = append(rows, textRow(note))
	}
	if m.sessionNote != "" {
		rows = append(rows, textRow(m.sessionNote))
	}
	rows = append(rows, headingRow("Running sessions"))
	sessions := m.sessionTarget(d)
	switch len(sessions) {
	case 0:
		rows = append(rows, textRow("No running project sessions."))
	case 1:
		rows = append(rows, textRow(m.agentKey("r")+" Return to "+sessionHarness(sessions[0])+"   "+m.agentKey("x")+" End session"))
	default:
		rows = append(rows, textRow(m.agentKey("r")+" Choose a session   "+m.agentKey("x")+" End a session"))
	}
	for _, s := range sessions {
		rows = append(rows, textRow(m.tint("●", toneSuccess)+" "+fmt.Sprintf("%s · %s · started %s", sessionHarness(s), safe(s.Labels.Kind), age(d.now(), s.Started))))
	}
	return rows
}

func (m *Model) projectSessionKey(d *detailState, key string) tea.Cmd {
	switch key {
	case "esc":
		m.generation++
		m.details = m.details[:len(m.details)-1]
	case "v":
		if d.panel == projectSessions {
			return m.openDetail(detailLocation{owner: d.owner, panel: projectTalks})
		}
	case "r":
		return m.loadDetail()
	case "h", "s", "c":
		if d.panel == projectSessions {
			m.projectDispatchKey(d, key)
		}
	case "up", "down":
		if d.panel == projectTalks && d.itemCount() != 0 {
			m.selectDetail(key)
			return nil
		}
		m.scrollDetail(key, 1)
	case "left", "right":
		m.scrollDetail(key, 1)
	case "pgup", "pgdown":
		return m.detailPageKey(key)
	}
	return nil
}
